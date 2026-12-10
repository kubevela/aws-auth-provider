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
)

var _ = Describe("commonLabels", func() {
	// The defaults render every kind, the serving certificate Secret included.
	const allObjects = minimal
	const withLabels = allObjects + "commonLabels:\n  team: platform\n  cost-center: \"42\"\n"
	want := map[string]string{"team": "platform", "cost-center": "42"}

	It("labels every object and the pod template", func() {
		objs := renderOK(name, withLabels)
		Expect(objs.kinds()).To(HaveLen(len(renderOK(name, allObjects))))
		for _, obj := range objs {
			Expect(obj.GetLabels()).To(HaveKeyWithValue("team", "platform"), obj.GetKind())
			Expect(obj.GetLabels()).To(HaveKeyWithValue("cost-center", "42"), obj.GetKind())
		}
		podLabels, _, err := unstructured.NestedStringMap(objs.one("Deployment", name).Object, "spec", "template", "metadata", "labels")
		Expect(err).NotTo(HaveOccurred())
		Expect(podLabels).To(Equal(mergeLabels(podLabelsOf(renderOK(name, allObjects)), want)))
	})

	It("labels every object with tls.secretName", func() {
		objs := renderOK(name, minimal+tlsValues+"commonLabels:\n  team: platform\n")
		Expect(objs.kinds()).To(HaveLen(len(renderOK(name, minimal+tlsValues))))
		for _, obj := range objs {
			Expect(obj.GetLabels()).To(HaveKeyWithValue("team", "platform"), obj.GetKind())
		}
	})

	It("changes nothing but the labels", func() {
		with, without := renderOK(name, withLabels), renderOK(name, allObjects)
		for i := range with {
			stripLabels(&with[i], want)
			stripLabels(&without[i], want)
		}
		Expect(with).To(Equal(without))
	})

	It("renders numbers and booleans as label strings", func() {
		objs := renderOK(name, allObjects+"commonLabels:\n  team: 1\n  build: 12345678\n  canary: true\n")
		for _, obj := range objs {
			labels, _, err := unstructured.NestedStringMap(obj.Object, "metadata", "labels")
			Expect(err).NotTo(HaveOccurred(), obj.GetKind())
			Expect(labels).To(HaveKeyWithValue("team", "1"), obj.GetKind())
			Expect(labels).To(HaveKeyWithValue("build", "12345678"), obj.GetKind())
			Expect(labels).To(HaveKeyWithValue("canary", "true"), obj.GetKind())
		}
		Expect(podLabelsOf(objs)).To(HaveKeyWithValue("build", "12345678"))
	})

	It("renders the same with an empty value as without it", func() {
		Expect(renderOK(name, allObjects+"commonLabels: {}\n")).To(Equal(renderOK(name, allObjects)))
	})
})

func podLabelsOf(objs objects) map[string]string {
	GinkgoHelper()
	labels, _, err := unstructured.NestedStringMap(objs.one("Deployment", name).Object, "spec", "template", "metadata", "labels")
	Expect(err).NotTo(HaveOccurred())
	return labels
}

func mergeLabels(base, extra map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// stripLabels removes the labels and the config checksums, which hash the labelled objects.
func stripLabels(obj *unstructured.Unstructured, remove map[string]string) {
	GinkgoHelper()
	drop := func(labels map[string]string) map[string]string {
		for k := range remove {
			delete(labels, k)
		}
		return labels
	}
	obj.SetLabels(drop(obj.GetLabels()))
	if obj.GetKind() != "Deployment" {
		return
	}
	podLabels, _, err := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
	Expect(err).NotTo(HaveOccurred())
	Expect(unstructured.SetNestedStringMap(obj.Object, drop(podLabels), "spec", "template", "metadata", "labels")).To(Succeed())
	unstructured.RemoveNestedField(obj.Object, "spec", "template", "metadata", "annotations", "checksum/config")
	unstructured.RemoveNestedField(obj.Object, "spec", "template", "metadata", "annotations", "checksum/serviceaccount")
}
