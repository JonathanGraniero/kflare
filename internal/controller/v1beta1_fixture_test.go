/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// V1beta1Fixture is a kind only the tests know, served as v1alpha1 and
// v1beta1 as kflare-gen serves a kind that generator.yaml lists under v1beta1.
// Its CRD, testdata/crd/kflare.dev_v1beta1fixtures.yaml, is what controller-gen
// writes for kflare-gen's output of a KV namespace kind listed there: no Go
// type of it is needed, as the specs read and write it through both versions
// as unstructured objects.
var _ = Describe("a kind served as v1alpha1 and v1beta1", func() {
	ctx := context.Background()
	const (
		alpha = "kflare.dev/v1alpha1"
		beta  = "kflare.dev/v1beta1"
	)

	// object returns a V1beta1Fixture named name in version, holding spec.
	object := func(version, name string, spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": version,
			"kind":       "V1beta1Fixture",
			"metadata":   map[string]any{"name": name, "namespace": "default"},
			"spec":       spec,
		}}
	}
	// get reads the V1beta1Fixture name through version.
	get := func(version, name string) *unstructured.Unstructured {
		obj := object(version, name, nil)
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: name}, obj)).To(Succeed())
		return obj
	}
	spec := func(title string) map[string]any {
		return map[string]any{"accountRef": map[string]any{"name": "account"}, "title": title}
	}
	cleanup := func(obj client.Object) {
		DeferCleanup(func() { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed()) })
	}

	It("has one schema in both versions, stores v1alpha1 and converts with None", func() {
		data, err := os.ReadFile(filepath.Join("testdata", "crd", "kflare.dev_v1beta1fixtures.yaml"))
		Expect(err).NotTo(HaveOccurred())
		crd := &apiextensionsv1.CustomResourceDefinition{}
		Expect(yaml.Unmarshal(data, crd)).To(Succeed())
		Expect(crd.Spec.Versions).To(HaveLen(2))
		a, b := crd.Spec.Versions[0], crd.Spec.Versions[1]
		Expect([]string{a.Name, b.Name}).To(Equal([]string{"v1alpha1", "v1beta1"}))
		Expect(a.Served && a.Storage).To(BeTrue())
		Expect(b.Served && !b.Storage).To(BeTrue())
		Expect(b.Schema).To(Equal(a.Schema))
		Expect(b.Subresources).To(Equal(a.Subresources))
		Expect(b.AdditionalPrinterColumns).To(Equal(a.AdditionalPrinterColumns))
		Expect(crd.Spec.Conversion).To(BeNil(), "no conversion: the API server's default, None")
	})

	It("reads through v1beta1 what was written through v1alpha1", func() {
		created := object(alpha, "v1beta1-from-alpha", spec("written as v1alpha1"))
		Expect(k8sClient.Create(ctx, created)).To(Succeed())
		cleanup(created)

		read := get(beta, created.GetName())
		Expect(read.GetAPIVersion()).To(Equal(beta))
		Expect(read.Object["spec"]).To(Equal(spec("written as v1alpha1")))

		// A status written through v1beta1 is read back through v1alpha1.
		Expect(unstructured.SetNestedField(read.Object, "0123456789abcdef", "status", "cloudflareMetadata",
			"namespaceID")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, read)).To(Succeed())
		id, _, err := unstructured.NestedString(get(alpha, created.GetName()).Object, "status", "cloudflareMetadata",
			"namespaceID")
		Expect(err).NotTo(HaveOccurred())
		Expect(id).To(Equal("0123456789abcdef"))
	})

	It("reads through v1alpha1 what was written through v1beta1", func() {
		created := object(beta, "v1beta1-from-beta", spec("written as v1beta1"))
		Expect(k8sClient.Create(ctx, created)).To(Succeed())
		cleanup(created)

		read := get(alpha, created.GetName())
		Expect(read.GetAPIVersion()).To(Equal(alpha))
		Expect(read.Object["spec"]).To(Equal(spec("written as v1beta1")))

		// An update through v1beta1 is read back through v1alpha1.
		updated := get(beta, created.GetName())
		Expect(unstructured.SetNestedField(updated.Object, "renamed as v1beta1", "spec", "title")).To(Succeed())
		Expect(k8sClient.Update(ctx, updated)).To(Succeed())
		title, _, err := unstructured.NestedString(get(alpha, created.GetName()).Object, "spec", "title")
		Expect(err).NotTo(HaveOccurred())
		Expect(title).To(Equal("renamed as v1beta1"))
	})

	It("validates v1beta1 as it does v1alpha1", func() {
		err := k8sClient.Create(ctx, object(beta, "v1beta1-invalid", spec("")))
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "an empty title, below minLength: %v", err)

		created := object(beta, "v1beta1-immutable", spec("immutable account"))
		Expect(k8sClient.Create(ctx, created)).To(Succeed())
		cleanup(created)
		updated := get(beta, created.GetName())
		Expect(unstructured.SetNestedField(updated.Object, "other", "spec", "accountRef", "name")).To(Succeed())
		err = k8sClient.Update(ctx, updated)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "accountRef changed: %v", err)
		Expect(err.Error()).To(ContainSubstring("accountRef is immutable"))
	})
})
