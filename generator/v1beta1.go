/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"strings"

	"golang.org/x/tools/go/ast/astutil"
)

// A kind that generator.yaml lists under v1beta1 gets, besides its v1alpha1
// types, the same types in api/v1beta1, and controller-gen then writes both
// versions into its CRD. The schemas are the same, so the API server converts
// between them by changing apiVersion alone, and no conversion webhook is
// needed (docs/versioning.md, How a kind graduates).
const (
	betaDir              = "api/v1beta1"
	betaGroupVersionFile = betaDir + "/zz_generated.groupversion_info.go"
	// betaDeepCopyFile is controller-gen's, which writes it only while the
	// package has types.
	betaDeepCopyFile = betaDir + "/zz_generated.deepcopy.go"
)

// storageVersionMarker keeps v1alpha1 the version the API server stores, as
// controller-gen needs one marked once a CRD serves two.
const storageVersionMarker = "// +kubebuilder:storageversion\n"

// statusMarker is the line of a root type's markers that storageVersionMarker
// follows.
const statusMarker = "// +kubebuilder:subresource:status\n"

func betaTypesFile(lowerKind string) string {
	return betaDir + "/zz_generated." + lowerKind + "_types.go"
}

// serveV1beta1 adds kind's v1beta1 types, written from its v1alpha1 types,
// which it marks the storage version.
func (o *outputs) serveV1beta1(kind, header string) error {
	lower := strings.ToLower(kind)
	alpha, ok := o.files[typesFile(lower)]
	if !ok {
		return fmt.Errorf("v1beta1: kflare-gen generates no types for %s", kind)
	}
	if n := bytes.Count(alpha, []byte(statusMarker)); n != 1 {
		return fmt.Errorf("v1beta1: %s's types hold %d root types, want 1", kind, n)
	}
	beta, err := betaTypes(alpha)
	if err != nil {
		return fmt.Errorf("v1beta1: %s: %w", kind, err)
	}
	o.files[typesFile(lower)] = bytes.Replace(alpha, []byte(statusMarker),
		[]byte(statusMarker+storageVersionMarker), 1)
	o.files[betaTypesFile(lower)] = beta
	o.files[betaGroupVersionFile] = betaGroupVersion(header)
	return nil
}

// betaTypes returns a kind's v1alpha1 types source as package v1beta1. The
// hand-written types they use, such as RulesetRuleSpec or a kind's extras,
// stay in api/v1alpha1 and are named from there, so that both versions have
// one schema.
func betaTypes(alpha []byte) ([]byte, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "", alpha, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	declared := map[string]bool{}
	for _, d := range f.Decls {
		if g, ok := d.(*ast.GenDecl); ok {
			for _, s := range g.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					declared[s.Name.Name] = true
				case *ast.ValueSpec:
					for _, n := range s.Names {
						declared[n.Name] = true
					}
				}
			}
		}
	}
	qualified := false
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			// A name from another package (metav1.Condition), or a field. The
			// types files select only from packages and receivers, so there is no
			// name to qualify on the left.
			return false
		case *ast.Field:
			// Only a field's type names a type; its names are its own.
			ast.Inspect(n.Type, visit)
			return false
		case *ast.FuncDecl:
			if n.Recv != nil {
				ast.Inspect(n.Recv, visit)
			}
			ast.Inspect(n.Type, visit)
			if n.Body != nil {
				ast.Inspect(n.Body, visit)
			}
			return false
		case *ast.TypeSpec:
			ast.Inspect(n.Type, visit)
			return false
		case *ast.ValueSpec:
			// The types files' constants have no type or a basic one, and literal
			// values, so they name none of api/v1alpha1's types.
			return false
		case *ast.Ident:
			if n.IsExported() && !declared[n.Name] {
				// The printer writes a name as it is, so this reads as a
				// qualified identifier once formatted.
				n.Name = "v1alpha1." + n.Name
				qualified = true
			}
		}
		return true
	}
	for _, d := range f.Decls {
		ast.Inspect(d, visit)
	}
	f.Name.Name = "v1beta1"
	if qualified {
		astutil.AddImport(fset, f, kflareModule+"/"+apiDir)
	}
	var b bytes.Buffer
	if err := format.Node(&b, fset, f); err != nil {
		return nil, err
	}
	return format.Source(b.Bytes())
}

// betaGroupVersion returns api/v1beta1's registration, as api/v1alpha1's
// hand-written groupversion_info.go registers v1alpha1.
func betaGroupVersion(header string) []byte {
	return []byte(strings.TrimRight(header, "\n") + "\n\n" + generatedMarker + `

// Package v1beta1 contains API Schema definitions for the kflare.dev v1beta1
// API group. Its kinds have their v1alpha1 schema; v1alpha1 is their storage
// version.
// +kubebuilder:object:generate=true
// +groupName=kflare.dev
package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is group version used to register these objects
	GroupVersion = schema.GroupVersion{Group: "kflare.dev", Version: "v1beta1"}

	// SchemeBuilder collects the functions that add this group-version's types
	// to a scheme. Each type registers itself with register in an init function.
	SchemeBuilder = runtime.NewSchemeBuilder(addGroupVersion)

	// AddToScheme adds the types in this group-version to the given scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

// addGroupVersion adds the meta types every group-version needs (ListOptions,
// WatchEvent, ...).
func addGroupVersion(s *runtime.Scheme) error {
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}

// register adds objects to the group-version when AddToScheme runs.
func register(objects ...runtime.Object) {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, objects...)
		return nil
	})
}
`)
}
