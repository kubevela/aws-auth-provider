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
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func as[T any](obj unstructured.Unstructured) T {
	GinkgoHelper()
	var out T
	Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &out)).To(Succeed())
	return out
}

func ofKind(objs objects, kind string) objects {
	var out objects
	for _, obj := range objs {
		if obj.GetKind() == kind {
			out = append(out, obj)
		}
	}
	return out
}

func selectorLabels(release string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":     name,
		"app.kubernetes.io/instance": release,
	}
}

func serviceAccountSubject(namespace string) []rbacv1.Subject {
	return []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: namespace}}
}

var _ = Describe("RBAC", func() {
	secretRules := []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"create"}},
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "update"},
			ResourceNames: []string{"cluster-credential-provider-aws"}},
	}
	otherRules := []rbacv1.PolicyRule{
		{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get"},
			ResourceNames: []string{name}},
		{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"create"}},
		{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"}, Verbs: []string{"get", "update"},
			ResourceNames: []string{name}},
	}

	DescribeTable("gives the Role exactly the Secret, Deployment and Lease rules",
		func(values string, extra []rbacv1.PolicyRule) {
			role := as[rbacv1.Role](renderOK(name, minimal+values).one("Role", name))
			Expect(role.Namespace).To(Equal("vela-system"))
			want := append(append(append([]rbacv1.PolicyRule{}, secretRules...), extra...), otherRules...)
			Expect(role.Rules).To(Equal(want))
		},
		Entry("with get, list, watch and update on the serving certificate Secret by default", "", []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list", "watch", "update"},
				ResourceNames: []string{servingCertSecret}},
		}),
		Entry("without it when tls.secretName gives the certificate", tlsValues, nil),
	)

	It("binds the Role to the provider's ServiceAccount", func() {
		binding := as[rbacv1.RoleBinding](renderOK(name, minimal).one("RoleBinding", name))
		Expect(binding.Namespace).To(Equal("vela-system"))
		Expect(binding.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name}))
		Expect(binding.Subjects).To(Equal(serviceAccountSubject("vela-system")))
	})

	DescribeTable("gives the ClusterRole only TokenReview create, bound to the ServiceAccount",
		func(namespace string) {
			clusterName := name + "-" + namespace
			values := minimal + "gateway:\n  secretNamespace: " + namespace + "\n"
			objs, err := render(name, namespace, values)
			Expect(err).NotTo(HaveOccurred())

			clusterRole := as[rbacv1.ClusterRole](objs.one("ClusterRole", clusterName))
			Expect(clusterRole.Rules).To(Equal([]rbacv1.PolicyRule{
				{APIGroups: []string{"authentication.k8s.io"}, Resources: []string{"tokenreviews"}, Verbs: []string{"create"}},
			}))

			binding := as[rbacv1.ClusterRoleBinding](objs.one("ClusterRoleBinding", clusterName))
			Expect(binding.RoleRef).To(Equal(rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: clusterName}))
			Expect(binding.Subjects).To(Equal(serviceAccountSubject(namespace)))
		},
		Entry("in vela-system", "vela-system"),
		Entry("in hub-system", "hub-system"),
	)

	It("keeps the Role, its binding and the ServiceAccount in gateway.secretNamespace when gateway.namespace differs", func() {
		values := minimal + "gateway:\n  secretNamespace: hub-system\n  namespace: gw-ns\n"
		objs, err := render(name, "hub-system", values)
		Expect(err).NotTo(HaveOccurred())
		Expect(as[rbacv1.Role](objs.one("Role", name)).Namespace).To(Equal("hub-system"))
		Expect(as[corev1.ServiceAccount](objs.one("ServiceAccount", name)).Namespace).To(Equal("hub-system"))
		Expect(as[rbacv1.RoleBinding](objs.one("RoleBinding", name)).Subjects).To(Equal(serviceAccountSubject("hub-system")))
		Expect(as[rbacv1.ClusterRoleBinding](objs.one("ClusterRoleBinding", name+"-hub-system")).Subjects).To(Equal(serviceAccountSubject("hub-system")))
	})

	It("has no wildcard, no patch or delete, and list or watch only on the named serving certificate Secret", func() {
		objs := renderOK(name, minimal)
		var rules []rbacv1.PolicyRule
		for _, obj := range ofKind(objs, "Role") {
			rules = append(rules, as[rbacv1.Role](obj).Rules...)
		}
		for _, obj := range ofKind(objs, "ClusterRole") {
			rules = append(rules, as[rbacv1.ClusterRole](obj).Rules...)
		}
		Expect(rules).NotTo(BeEmpty())
		for _, rule := range rules {
			Expect(rule.Verbs).NotTo(ContainElement(BeElementOf("*", "patch", "delete")))
			if slices.ContainsFunc(rule.Verbs, func(v string) bool { return v == "list" || v == "watch" }) {
				Expect(rule.ResourceNames).To(Equal([]string{servingCertSecret}))
			}
			Expect(rule.Resources).NotTo(ContainElement("*"))
			Expect(rule.APIGroups).NotTo(ContainElement("*"))
		}
	})
})

var _ = Describe("Service", func() {
	DescribeTable("exposes only the gRPC port as a ClusterIP Service, which cluster-gateway dials",
		func(values string) {
			svc := as[corev1.Service](renderOK(name, minimal+values).one("Service", name))
			Expect(svc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
			Expect(svc.Spec.Ports).To(HaveLen(1))
			Expect(svc.Spec.Ports[0].Port).To(BeEquivalentTo(8443))
			Expect(svc.Spec.Ports[0].TargetPort).To(Equal(intstr.FromString("grpc")))
			Expect(svc.Spec.Selector).To(Equal(selectorLabels(name)))
		},
		Entry("by default", ""),
		Entry("with tls.secretName", tlsValues),
	)
})

var _ = Describe("serving certificate Secret", func() {
	It("is given empty and kept, so the provider needs no create for it", func() {
		s := as[corev1.Secret](renderOK(name, minimal).one("Secret", servingCertSecret))
		Expect(s.Namespace).To(Equal("vela-system"))
		Expect(s.Data).To(BeEmpty())
		Expect(s.StringData).To(BeEmpty())
		Expect(s.Annotations).To(HaveKeyWithValue("helm.sh/resource-policy", "keep"))
		Expect(s.Type).To(Equal(corev1.SecretTypeOpaque))
	})

	It("is not rendered with tls.secretName", func() {
		Expect(ofKind(renderOK(name, minimal+tlsValues), "Secret")).To(BeEmpty())
	})
})

var _ = Describe("NetworkPolicy", func() {
	port := func(n int) []networkingv1.NetworkPolicyPort {
		p := intstr.FromInt32(int32(n))
		tcp := corev1.ProtocolTCP
		return []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &p}}
	}

	DescribeTable("lets the gRPC port in from the namespace's pods and the health port from anywhere",
		func(values string, gatewayLabels map[string]string) {
			policy := as[networkingv1.NetworkPolicy](renderOK(name, minimal+values).one("NetworkPolicy", name))
			Expect(policy.Spec.PodSelector).To(Equal(metav1.LabelSelector{MatchLabels: selectorLabels(name)}))
			Expect(policy.Spec.PolicyTypes).To(Equal([]networkingv1.PolicyType{networkingv1.PolicyTypeIngress}))
			Expect(policy.Spec.Egress).To(BeEmpty())
			Expect(policy.Spec.Ingress).To(Equal([]networkingv1.NetworkPolicyIngressRule{
				{Ports: port(8443), From: []networkingv1.NetworkPolicyPeer{
					{PodSelector: &metav1.LabelSelector{MatchLabels: gatewayLabels}},
				}},
				{Ports: port(8081)},
			}))
		},
		Entry("any pod by default", "", nil),
		Entry("only gateway pods with gatewayPodLabels", "networkPolicy:\n  gatewayPodLabels:\n    app: gateway\n",
			map[string]string{"app": "gateway"}),
	)

	It("lets the gRPC port in only from gateway.namespace when it is set", func() {
		values := minimal + "gateway:\n  namespace: gw-ns\nnetworkPolicy:\n  gatewayPodLabels:\n    app: gateway\n"
		policy := as[networkingv1.NetworkPolicy](renderOK(name, values).one("NetworkPolicy", name))
		Expect(policy.Namespace).To(Equal("vela-system"))
		Expect(policy.Spec.Ingress[0].From).To(Equal([]networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "gw-ns"}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app": "gateway"}},
		}}))
	})

	It("is not rendered when disabled", func() {
		objs := renderOK(name, minimal+"networkPolicy:\n  enabled: false\n")
		Expect(ofKind(objs, "NetworkPolicy")).To(BeEmpty())
	})
})

var _ = Describe("PodDisruptionBudget", func() {
	DescribeTable("is rendered only when enabled and replicas is above 1",
		func(values string, want bool) {
			pdbs := ofKind(renderOK(name, minimal+values), "PodDisruptionBudget")
			if !want {
				Expect(pdbs).To(BeEmpty())
				return
			}
			Expect(pdbs).To(HaveLen(1))
			pdb := as[policyv1.PodDisruptionBudget](pdbs[0])
			Expect(pdb.Name).To(Equal(name))
			Expect(pdb.Spec.MinAvailable).To(Equal(ptrTo(intstr.FromInt32(1))))
			Expect(pdb.Spec.MaxUnavailable).To(BeNil())
			Expect(pdb.Spec.UnhealthyPodEvictionPolicy).To(Equal(ptrTo(policyv1.AlwaysAllow)))
			Expect(pdb.Spec.Selector).To(Equal(&metav1.LabelSelector{MatchLabels: selectorLabels(name)}))
		},
		Entry("one by default", "", true),
		Entry("one when enabled with the default replicas", "podDisruptionBudget:\n  enabled: true\n", true),
		Entry("none when enabled with replicas 1", "podDisruptionBudget:\n  enabled: true\nreplicas: 1\n", false),
		Entry("none with replicas 2 when not enabled", "replicas: 2\npodDisruptionBudget:\n  enabled: false\n", false),
		Entry("one when enabled with replicas 2", "podDisruptionBudget:\n  enabled: true\nreplicas: 2\n", true),
	)

	It("leaves out unhealthyPodEvictionPolicy before Kubernetes 1.27", func() {
		objs, err := helmTemplate(name, "vela-system", minimal, "--kube-version", "1.26.0")
		Expect(err).NotTo(HaveOccurred())
		pdbs := ofKind(objs, "PodDisruptionBudget")
		Expect(pdbs).To(HaveLen(1))
		Expect(as[policyv1.PodDisruptionBudget](pdbs[0]).Spec.UnhealthyPodEvictionPolicy).To(BeNil())
	})
})

func ptrTo[T any](v T) *T { return &v }
