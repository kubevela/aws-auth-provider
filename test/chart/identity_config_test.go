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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

const (
	roleArnAnnotation = "eks.amazonaws.com/role-arn"
	hubRole           = "arn:aws:iam::111111111111:role/vela-provider-hub"
	clusterRole       = "arn:aws:iam::222222222222:role/vela-{cluster}"
	pathRole          = "arn:aws:iam::333333333333:role/path/a:b"
)

func renderOK(release, values string) objects {
	GinkgoHelper()
	objs, err := render(release, "vela-system", values)
	Expect(err).NotTo(HaveOccurred())
	return objs
}

func settings(values string) map[string]any {
	GinkgoHelper()
	cm := renderOK(name, values).one("ConfigMap", name)
	data, found, err := unstructured.NestedString(cm.Object, "data", "config.yaml")
	Expect(err).NotTo(HaveOccurred())
	Expect(found).To(BeTrue())
	var out map[string]any
	Expect(yaml.UnmarshalStrict([]byte(data), &out)).To(Succeed())
	return out
}

var _ = Describe("ServiceAccount", func() {
	DescribeTable("annotations",
		func(values string, want map[string]string, absent []string) {
			sa := renderOK(name, minimal+values).one("ServiceAccount", name)
			annotations := sa.GetAnnotations()
			for k, v := range want {
				Expect(annotations).To(HaveKeyWithValue(k, v))
			}
			for _, k := range absent {
				Expect(annotations).NotTo(HaveKey(k))
			}
		},
		Entry("no role-arn by default", "", nil, []string{roleArnAnnotation}),
		Entry("role-arn from irsa.roleArn", "irsa:\n  roleArn: "+hubRole+"\n",
			map[string]string{roleArnAnnotation: hubRole}, nil),
		Entry("serviceAccount.annotations added", "serviceAccount:\n  annotations:\n    example.com/team: platform\n",
			map[string]string{"example.com/team": "platform"}, []string{roleArnAnnotation}),
		Entry("both kept", "irsa:\n  roleArn: "+hubRole+"\nserviceAccount:\n  annotations:\n    example.com/team: platform\n",
			map[string]string{roleArnAnnotation: hubRole, "example.com/team": "platform"}, nil),
	)
})

var _ = Describe("settings ConfigMap", func() {
	DescribeTable("holds exactly allowedRoles and the effective defaultIdentity",
		func(values, identity string) {
			Expect(settings(minimal + values)).To(Equal(map[string]any{
				"allowedRoles":    []any{clusterRole},
				"defaultIdentity": identity,
			}))
		},
		Entry("podIdentity by default", "", "podIdentity"),
		Entry("irsa when set", "defaultIdentity: irsa\n", "irsa"),
		Entry("podIdentity when irsa.roleArn is set and defaultIdentity is empty", "irsa:\n  roleArn: "+hubRole+"\n", "podIdentity"),
		Entry("irsa when set alongside irsa.roleArn", "irsa:\n  roleArn: "+hubRole+"\ndefaultIdentity: irsa\n", "irsa"),
		Entry("podIdentity when set alongside irsa.roleArn", "irsa:\n  roleArn: "+hubRole+"\ndefaultIdentity: podIdentity\n", "podIdentity"),
	)

	It("keeps the role ARNs unchanged and in order", func() {
		values := "allowedRoles:\n  - \"" + pathRole + "\"\n  - \"" + clusterRole + "\"\n"
		Expect(settings(values)).To(HaveKeyWithValue("allowedRoles", []any{pathRole, clusterRole}))
	})
})

var _ = Describe("labels", func() {
	It("puts the name and instance labels on every object", func() {
		objs := renderOK("my-release", minimal)
		Expect(objs).NotTo(BeEmpty())
		for _, obj := range objs {
			Expect(obj.GetLabels()).To(HaveKeyWithValue("app.kubernetes.io/name", name), obj.GetKind())
			Expect(obj.GetLabels()).To(HaveKeyWithValue("app.kubernetes.io/instance", "my-release"), obj.GetKind())
		}
	})
})
