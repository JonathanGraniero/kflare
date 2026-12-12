/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

// kyvernoPolicyLists reads the lists the Kyverno policy for a zone shared between clusters
// (config/kyverno/shared-zone.yaml) names kflare's kinds and labels by: its variables whose expression is a list of
// strings, by name. A kind or label the policy leaves out is one it lets through, so these specs keep it in step.
var kyvernoPolicyLists = sync.OnceValues(func() (map[string][]string, error) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "kyverno", "shared-zone.yaml"))
	if err != nil {
		return nil, err
	}
	var policy struct {
		Spec struct {
			Variables []struct{ Name, Expression string }
		}
	}
	if err := yaml.Unmarshal(data, &policy); err != nil {
		return nil, err
	}
	quoted := regexp.MustCompile(`'([^']*)'`)
	lists := map[string][]string{}
	for _, v := range policy.Spec.Variables {
		if strings.HasPrefix(v.Expression, "[") {
			for _, m := range quoted.FindAllStringSubmatch(v.Expression, -1) {
				lists[v.Name] = append(lists[v.Name], m[1])
			}
		}
	}
	return lists, nil
})

func kyvernoPolicyList(name string) []string {
	GinkgoHelper()
	lists, err := kyvernoPolicyLists()
	Expect(err).NotTo(HaveOccurred())
	Expect(lists).To(HaveKey(name))
	return lists[name]
}

var _ = Describe("The Kyverno policy for a zone shared between clusters", func() {
	It("names every kind that names a Zone: by its hostname, or as one that changes the zone as a whole", func() {
		var hostnameKinds, zoneWideKinds []string
		for _, d := range generatedZoneDependents {
			mapping, err := k8sClient.RESTMapper().RESTMapping(
				schema.GroupKind{Group: cloudflarev1alpha1.GroupVersion.Group, Kind: d.kind})
			Expect(err).NotTo(HaveOccurred())
			if d.zone != nil {
				hostnameKinds = append(hostnameKinds, mapping.Resource.Resource)
			} else {
				zoneWideKinds = append(zoneWideKinds, mapping.Resource.Resource)
			}
		}
		Expect(kyvernoPolicyList("hostnameKinds")).To(ConsistOf(hostnameKinds))
		Expect(kyvernoPolicyList("zoneWideKinds")).To(ConsistOf(zoneWideKinds))
	})

	// The generated kinds' shared specs check their own (describeCRUDKind).
	It("names the claim labels of the kinds without shared specs", func() {
		Expect(kyvernoPolicyList("claimLabels")).To(ContainElements(tunnelConfigurationKind.claimLabel,
			workerScriptKind.claimLabel))
	})

	It("guards the annotation kflare records a create in", func() {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "kyverno", "shared-zone.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(data)).To(ContainSubstring("'" + reconciler.CreatingAnnotation + "' in variables.annotations"))
	})
})
