/*
Copyright 2026 The KubeVela Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package chart_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	tlsDir        = "/etc/credential-provider-aws-tls"
	checksumKey   = "checksum/config"
	saChecksumKey = "checksum/serviceaccount"
)

func deployment(values string) appsv1.Deployment {
	GinkgoHelper()
	return as[appsv1.Deployment](renderOK(name, values).one("Deployment", name))
}

func container(values string) corev1.Container {
	GinkgoHelper()
	containers := deployment(values).Spec.Template.Spec.Containers
	Expect(containers).To(HaveLen(1))
	return containers[0]
}

// defaultArgs are the arguments by default; tls.secretName adds the three file flags.
var defaultArgs = []string{
	"--config-file=/etc/credential-provider-aws/config.yaml",
	"--name=aws",
	"--namespace=vela-system",
	"--allowed-caller=system:serviceaccount:vela-system:kubevela-cluster-gateway",
	"--deployment-name=credential-provider-aws",
	"--leader-elect-lease-duration=15s",
	"--leader-elect-renew-deadline=10s",
	"--leader-elect-retry-period=2s",
	"--health-check-interval=30s",
}

const (
	tlsValues         = "tls:\n  secretName: provider-tls\n"
	servingCertSecret = "credential-provider-aws-serving-cert"
)

var _ = Describe("Deployment", func() {
	It("runs two replicas with a surge-only rolling update under the provider's ServiceAccount", func() {
		d := deployment(minimal)
		Expect(d.Name).To(Equal(name))
		Expect(d.Namespace).To(Equal("vela-system"))
		Expect(d.Spec.Replicas).To(Equal(ptrTo(int32(2))))
		Expect(d.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
		Expect(d.Spec.Strategy.RollingUpdate).To(Equal(&appsv1.RollingUpdateDeployment{
			MaxSurge:       ptrTo(intstr.FromInt32(1)),
			MaxUnavailable: ptrTo(intstr.FromInt32(0)),
		}))
		Expect(d.Spec.Selector.MatchLabels).To(Equal(selectorLabels(name)))
		for k, v := range selectorLabels(name) {
			Expect(d.Spec.Template.Labels).To(HaveKeyWithValue(k, v))
		}
		Expect(d.Spec.Template.Spec.ServiceAccountName).To(Equal(name))
		Expect(d.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(ptrTo(int64(30))))
	})

	DescribeTable("image",
		func(values, want string) {
			Expect(container(minimal + values).Image).To(Equal(want))
		},
		Entry("the chart's appVersion by default", "", "oamdev/credential-provider-aws:v0.1.0"),
		Entry("image.tag when set", "image:\n  tag: v9\n", "oamdev/credential-provider-aws:v9"),
	)

	It("passes exactly the default arguments", func() {
		c := container(minimal)
		Expect(c.Command).To(BeEmpty())
		Expect(c.Args).To(Equal(defaultArgs))
	})

	It("uses the release namespace and the gateway's ServiceAccount", func() {
		values := minimal + "gateway:\n  secretNamespace: hub-system\n  serviceAccount: cluster-gateway\n"
		objs, err := render(name, "hub-system", values)
		Expect(err).NotTo(HaveOccurred())
		args := as[appsv1.Deployment](objs.one("Deployment", name)).Spec.Template.Spec.Containers[0].Args
		Expect(args).To(ContainElements(
			"--namespace=hub-system",
			"--allowed-caller=system:serviceaccount:hub-system:cluster-gateway",
		))
		Expect(args).NotTo(ContainElement(ContainSubstring("vela-system")))
	})

	It("takes the caller's namespace from gateway.namespace when cluster-gateway runs elsewhere", func() {
		values := minimal + "gateway:\n  secretNamespace: hub-system\n  namespace: gw-ns\n  serviceAccount: cluster-gateway\n"
		objs, err := render(name, "hub-system", values)
		Expect(err).NotTo(HaveOccurred())
		args := as[appsv1.Deployment](objs.one("Deployment", name)).Spec.Template.Spec.Containers[0].Args
		Expect(args).To(ContainElements(
			"--namespace=hub-system",
			"--allowed-caller=system:serviceaccount:gw-ns:cluster-gateway",
		))
	})

	It("passes the leader election values and the health check interval", func() {
		values := minimal + "leaderElection:\n  leaseDuration: 60s\n  renewDeadline: 40s\n  retryPeriod: 5s\nhealthCheckInterval: 1m\n"
		Expect(container(values).Args).To(ContainElements(
			"--leader-elect-lease-duration=60s",
			"--leader-elect-renew-deadline=40s",
			"--leader-elect-retry-period=5s",
			"--health-check-interval=1m",
		))
	})

	DescribeTable("environment",
		func(values string, want []corev1.EnvVar) {
			Expect(container(minimal + values).Env).To(Equal(want))
		},
		Entry("POD_NAME from the pod", "", []corev1.EnvVar{podName()}),
		Entry("POD_NAME with tls.secretName", tlsValues, []corev1.EnvVar{podName()}),
		Entry("extraEnv appended", "extraEnv:\n  - name: AWS_REGION\n    value: eu-west-1\n",
			[]corev1.EnvVar{podName(), {Name: "AWS_REGION", Value: "eu-west-1"}}),
	)

	It("exposes the gRPC and health ports", func() {
		Expect(container(minimal).Ports).To(Equal([]corev1.ContainerPort{
			{Name: "grpc", ContainerPort: 8443, Protocol: corev1.ProtocolTCP},
			{Name: "health", ContainerPort: 8081, Protocol: corev1.ProtocolTCP},
		}))
	})

	tcpHealth := corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(8081)}}

	DescribeTable("starts and stays alive through TCP, and is ready through gRPC health, on the health port",
		func(values string) {
			c := container(minimal + values)
			Expect(c.StartupProbe).To(Equal(&corev1.Probe{
				ProbeHandler:        tcpHealth,
				InitialDelaySeconds: 2,
				PeriodSeconds:       2,
				FailureThreshold:    15,
			}))
			Expect(c.LivenessProbe).To(Equal(&corev1.Probe{ProbeHandler: tcpHealth}))
			Expect(c.ReadinessProbe).To(Equal(&corev1.Probe{
				ProbeHandler:  corev1.ProbeHandler{GRPC: &corev1.GRPCAction{Port: 8081}},
				PeriodSeconds: 5,
			}))
		},
		Entry("by default", ""),
		Entry("with tls.secretName", tlsValues),
	)

	DescribeTable("rolls out with a surge and never advertises a pod IP",
		func(values string) {
			d := deployment(minimal + values)
			Expect(d.Spec.Strategy.Type).To(Equal(appsv1.RollingUpdateDeploymentStrategyType))
			Expect(d.Spec.Strategy.RollingUpdate.MaxSurge).To(Equal(ptrTo(intstr.FromInt32(1))))
			Expect(d.Spec.Strategy.RollingUpdate.MaxUnavailable).To(Equal(ptrTo(intstr.FromInt32(0))))
			Expect(d.Spec.Template.Spec.Containers[0].Args).NotTo(ContainElement("--advertise-pod-ip"))
		},
		Entry("by default", ""),
		Entry("with tls.secretName", tlsValues),
	)

	It("runs locked down", func() {
		Expect(container(minimal).SecurityContext).To(Equal(&corev1.SecurityContext{
			RunAsNonRoot:             ptrTo(true),
			RunAsUser:                ptrTo(int64(65532)),
			RunAsGroup:               ptrTo(int64(65532)),
			AllowPrivilegeEscalation: ptrTo(false),
			ReadOnlyRootFilesystem:   ptrTo(true),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		}))
	})

	It("mounts the settings ConfigMap read-only", func() {
		d := deployment(minimal)
		Expect(d.Spec.Template.Spec.Volumes).To(ConsistOf(corev1.Volume{
			Name:         "config",
			VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: name}}},
		}))
		Expect(d.Spec.Template.Spec.Containers[0].VolumeMounts).To(ConsistOf(
			corev1.VolumeMount{Name: "config", MountPath: "/etc/credential-provider-aws", ReadOnly: true},
		))
	})

	Describe("IRSA wiring", func() {
		const irsaValues = "irsa:\n  roleArn: " + hubRole + "\n"
		const tokenDir = "/var/run/secrets/credential-provider-aws/irsa"

		// The EKS pod identity webhook skips IRSA for a ServiceAccount that also has a Pod
		// Identity association, so the pod would only get one identity. The chart wires it.
		It("sets the IRSA env, projected token and mount when irsa.roleArn is set", func() {
			d := deployment(minimal + irsaValues)
			c := d.Spec.Template.Spec.Containers[0]
			Expect(c.Env).To(Equal([]corev1.EnvVar{
				podName(),
				{Name: "AWS_ROLE_ARN", Value: hubRole},
				{Name: "AWS_WEB_IDENTITY_TOKEN_FILE", Value: tokenDir + "/token"},
			}))
			Expect(c.VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "irsa-token", MountPath: tokenDir, ReadOnly: true}))
			Expect(d.Spec.Template.Spec.Volumes).To(ContainElement(corev1.Volume{
				Name: "irsa-token",
				VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
					Sources: []corev1.VolumeProjection{{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
						Audience:          "sts.amazonaws.com",
						ExpirationSeconds: ptrTo(int64(86400)),
						Path:              "token",
					}}},
				}},
			}))
		})

		It("adds nothing for IRSA when irsa.roleArn is empty", func() {
			d := deployment(minimal)
			for _, v := range d.Spec.Template.Spec.Volumes {
				Expect(v.Name).NotTo(Equal("irsa-token"))
			}
			for _, e := range d.Spec.Template.Spec.Containers[0].Env {
				Expect(e.Name).NotTo(BeElementOf("AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE"))
			}
		})
	})

	Describe("checksums", func() {
		annotation := func(key, values string) string {
			GinkgoHelper()
			annotations := deployment(values).Spec.Template.Annotations
			Expect(annotations).To(HaveKey(key))
			Expect(annotations[key]).NotTo(BeEmpty())
			return annotations[key]
		}
		checksum := func(values string) string {
			GinkgoHelper()
			return annotation(checksumKey, values)
		}

		It("is the same for the same values", func() {
			Expect(checksum(minimal)).To(Equal(checksum(minimal)))
			Expect(annotation(saChecksumKey, minimal)).To(Equal(annotation(saChecksumKey, minimal)))
		})

		It("changes with the allowlist", func() {
			other := "allowedRoles:\n  - arn:aws:iam::444444444444:role/other\n"
			Expect(checksum(other)).NotTo(Equal(checksum(minimal)))
		})

		It("changes with defaultIdentity", func() {
			Expect(checksum(minimal + "defaultIdentity: irsa\n")).NotTo(Equal(checksum(minimal)))
		})

		DescribeTable("checksum/serviceaccount changes with the ServiceAccount",
			func(values string) {
				Expect(annotation(saChecksumKey, minimal+values)).NotTo(Equal(annotation(saChecksumKey, minimal)))
			},
			Entry("irsa.roleArn", "irsa:\n  roleArn: "+hubRole+"\n"),
			Entry("serviceAccount.annotations", "serviceAccount:\n  annotations:\n    example.com/team: platform\n"),
		)

		It("sits next to podAnnotations", func() {
			annotations := deployment(minimal + "podAnnotations:\n  team: platform\n").Spec.Template.Annotations
			Expect(annotations).To(HaveKeyWithValue("team", "platform"))
			Expect(annotations).To(HaveKey(checksumKey))
		})
	})

	Describe("TLS", func() {
		tlsArgs := []string{
			"--tls-cert-file=" + tlsDir + "/tls.crt",
			"--tls-key-file=" + tlsDir + "/tls.key",
			"--tls-ca-file=" + tlsDir + "/ca.crt",
		}

		It("mounts the Secret and passes the three files when tls.secretName is set", func() {
			d := deployment(minimal + tlsValues)
			c := d.Spec.Template.Spec.Containers[0]
			Expect(c.Args).To(Equal(append(append([]string{}, defaultArgs...), tlsArgs...)))
			Expect(d.Spec.Template.Spec.Volumes).To(ContainElement(corev1.Volume{
				Name:         "tls",
				VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "provider-tls"}},
			}))
			Expect(c.VolumeMounts).To(ContainElement(corev1.VolumeMount{Name: "tls", MountPath: tlsDir, ReadOnly: true}))
		})

		DescribeTable("never nests one volume mount inside another",
			func(values string) {
				mounts := container(minimal + values).VolumeMounts
				Expect(mounts).NotTo(BeEmpty())
				for _, a := range mounts {
					for _, b := range mounts {
						if a.Name != b.Name {
							Expect(b.MountPath).NotTo(HavePrefix(strings.TrimSuffix(a.MountPath, "/")+"/"),
								"%s is inside %s", b.MountPath, a.MountPath)
						}
					}
				}
			},
			Entry("by default", ""),
			Entry("with tls.secretName", "tls:\n  secretName: provider-tls\n"),
		)

		It("has neither the flags nor the mount without it", func() {
			d := deployment(minimal)
			c := d.Spec.Template.Spec.Containers[0]
			Expect(c.Args).NotTo(ContainElement(HavePrefix("--tls-")))
			for _, m := range c.VolumeMounts {
				Expect(m.MountPath).NotTo(Equal(tlsDir))
			}
			for _, v := range d.Spec.Template.Spec.Volumes {
				Expect(v.Secret).To(BeNil())
			}
		})
	})

	It("runs one replica with replicas 1", func() {
		Expect(deployment(minimal + "replicas: 1\n").Spec.Replicas).To(Equal(ptrTo(int32(1))))
	})

	It("prints a large terminationGracePeriodSeconds as an integer", func() {
		out, err := helmOutput(name, "vela-system", minimal+"terminationGracePeriodSeconds: 3600000\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(MatchRegexp(`(?m)^\s+terminationGracePeriodSeconds: 3600000$`))
	})

	It("requests CPU and memory but sets no limits by default", func() {
		r := container(minimal).Resources
		Expect(r.Limits).To(BeEmpty())
		Expect(r.Requests).To(HaveLen(2))
		Expect(r.Requests.Cpu().Cmp(resource.MustParse("50m"))).To(BeZero())
		Expect(r.Requests.Memory().Cmp(resource.MustParse("64Mi"))).To(BeZero())
	})

	DescribeTable("kubeVersion",
		func(version string, ok bool) {
			_, err := helmTemplate(name, "vela-system", minimal, "--kube-version", version)
			if ok {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(ContainSubstring("kubeVersion")))
		},
		Entry("refuses 1.23", "v1.23.0", false),
		Entry("accepts 1.24", "v1.24.0", true),
		Entry("accepts an EKS version string", "v1.31.2-eks-1234567", true),
	)

	It("passes scheduling, resources and pull secrets through", func() {
		values := minimal + `resources:
  requests:
    cpu: 10m
    memory: 32Mi
nodeSelector:
  kubernetes.io/os: linux
tolerations:
  - key: dedicated
    operator: Equal
    value: platform
    effect: NoSchedule
affinity:
  nodeAffinity:
    requiredDuringSchedulingIgnoredDuringExecution:
      nodeSelectorTerms:
        - matchExpressions:
            - key: zone
              operator: In
              values: [a]
imagePullSecrets:
  - name: registry
`
		pod := deployment(values).Spec.Template.Spec
		requests := pod.Containers[0].Resources.Requests
		Expect(requests).To(HaveLen(2))
		Expect(requests.Cpu().Cmp(resource.MustParse("10m"))).To(BeZero())
		Expect(requests.Memory().Cmp(resource.MustParse("32Mi"))).To(BeZero())
		Expect(pod.NodeSelector).To(Equal(map[string]string{"kubernetes.io/os": "linux"}))
		Expect(pod.Tolerations).To(Equal([]corev1.Toleration{
			{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "platform", Effect: corev1.TaintEffectNoSchedule},
		}))
		Expect(pod.Affinity).To(Equal(&corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}}},
			}},
		}}))
		Expect(pod.ImagePullSecrets).To(Equal([]corev1.LocalObjectReference{{Name: "registry"}}))
	})
})

var _ = Describe("Selectors under another release name", func() {
	It("each select labels the Deployment's pods carry", func() {
		objs := renderOK("my-release", minimal+"podDisruptionBudget:\n  enabled: true\n"+tlsValues)
		podLabels := as[appsv1.Deployment](objs.one("Deployment", name)).Spec.Template.Labels
		Expect(podLabels).To(HaveKeyWithValue("app.kubernetes.io/instance", "my-release"))
		selectors := map[string]map[string]string{
			"Service":             as[corev1.Service](objs.one("Service", name)).Spec.Selector,
			"NetworkPolicy":       as[networkingv1.NetworkPolicy](objs.one("NetworkPolicy", name)).Spec.PodSelector.MatchLabels,
			"PodDisruptionBudget": as[policyv1.PodDisruptionBudget](objs.one("PodDisruptionBudget", name)).Spec.Selector.MatchLabels,
		}
		for kind, selector := range selectors {
			Expect(selector).NotTo(BeEmpty(), kind)
			for k, v := range selector {
				Expect(podLabels).To(HaveKeyWithValue(k, v), kind)
			}
		}
	})
})

var _ = Describe("The default pod", func() {
	It("uses the pod network and keeps the ServiceAccount token", func() {
		pod := deployment(minimal).Spec.Template.Spec
		Expect(pod.HostNetwork).To(BeFalse())
		Expect(pod.AutomountServiceAccountToken).NotTo(Equal(ptrTo(false)))
	})
})

var _ = Describe("The default render", func() {
	It("has exactly the expected kinds and names", func() {
		clusterName := name + "-vela-system"
		Expect(renderOK(name, minimal).kinds()).To(Equal([]string{
			"ClusterRole/" + clusterName,
			"ClusterRoleBinding/" + clusterName,
			"ConfigMap/" + name,
			"Deployment/" + name,
			"NetworkPolicy/" + name,
			"PodDisruptionBudget/" + name,
			"Role/" + name,
			"RoleBinding/" + name,
			"Secret/" + servingCertSecret,
			"Service/" + name,
			"ServiceAccount/" + name,
		}))
	})
})

func podName() corev1.EnvVar {
	return corev1.EnvVar{Name: "POD_NAME", ValueFrom: &corev1.EnvVarSource{
		FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
	}}
}
