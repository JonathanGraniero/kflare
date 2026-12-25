/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// betaOutputs generates the test kinds named, a CRUD kind and a rule kind,
// and serves each as v1beta1 too. It returns their v1alpha1 types as they were
// before, and the outputs.
func betaOutputs(t *testing.T, crudKind, ruleKind string) (map[string][]byte, *outputs) {
	t.Helper()
	cfg, err := loadConfig(filepath.Join("testdata", "generator.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	spec := loadTestSpec(t)
	out := &outputs{files: map[string][]byte{}}
	for _, entry := range cfg.Kinds {
		if entry.Kind != crudKind {
			continue
		}
		svc := loadTestService(t, entry.Service)
		k, err := buildKind(entry, svc, spec)
		if err != nil {
			t.Fatal(err)
		}
		c, err := buildController(k, entry, svc, spec)
		if err != nil {
			t.Fatal(err)
		}
		if err := out.addKind(c, testHeader); err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range cfg.RuleKinds {
		if entry.Kind != ruleKind {
			continue
		}
		k, err := buildRuleKind(entry, testRuleLoader(t), spec)
		if err != nil {
			t.Fatal(err)
		}
		if err := out.addRuleKind(k, testHeader); err != nil {
			t.Fatal(err)
		}
	}
	before := map[string][]byte{}
	for _, kind := range []string{crudKind, ruleKind} {
		path := typesFile(strings.ToLower(kind))
		if out.files[path] == nil {
			t.Fatalf("testdata/generator.yaml generates no %s", kind)
		}
		before[kind] = out.files[path]
		if err := out.serveV1beta1(kind, testHeader); err != nil {
			t.Fatal(err)
		}
	}
	return before, out
}

// TestServeV1beta1 serves TestWorkerRoute, whose zoneRef is the hand-written
// ZoneReference, and TestExecuteRule, which embeds the hand-written
// RulesetRuleSpec, as v1beta1 too. Their v1alpha1 types only gain the storage
// version marker; their v1beta1 types are compared with golden files.
func TestServeV1beta1(t *testing.T) {
	before, out := betaOutputs(t, "TestWorkerRoute", "TestExecuteRule")
	for kind, alpha := range before {
		lower := strings.ToLower(kind)
		want := strings.Replace(string(alpha), statusMarker, statusMarker+storageVersionMarker, 1)
		if got := string(out.files[typesFile(lower)]); got != want || got == string(alpha) {
			t.Errorf("%s's v1alpha1 types gain only the storage version marker:\n%s", kind, got)
		}
	}
	golden := map[string]string{
		betaTypesFile("testworkerroute"): "zz_generated.testworkerroute_types.go.v1beta1.golden",
		betaTypesFile("testexecuterule"): "zz_generated.testexecuterule_types.go.v1beta1.golden",
		betaGroupVersionFile:             "zz_generated.groupversion_info.go.v1beta1.golden",
	}
	if len(out.files) != 2*4+len(golden) {
		t.Errorf("generated %d files, want each kind's four and %d for v1beta1", len(out.files), len(golden))
	}
	for path, name := range golden {
		got, ok := out.files[path]
		if !ok {
			t.Errorf("no %s", path)
			continue
		}
		file := filepath.Join("testdata", name)
		if *update {
			if err := os.WriteFile(file, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("%v (go test ./generator -run TestServeV1beta1 -update writes it)", err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from %s: review the change, then go test ./generator -run TestServeV1beta1 -update",
				path, file)
		}
	}
}

// TestV1beta1Compiles type-checks the v1beta1 types of TestServeV1beta1's kinds
// in api/v1beta1, with their v1alpha1 types in api/v1alpha1, as if kflare-gen
// had written them there. The test writes the deepcopy methods controller-gen
// would.
func TestV1beta1Compiles(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	_, out := betaOutputs(t, "TestWorkerRoute", "TestExecuteRule")
	overlay := map[string][]byte{}
	for _, kind := range []string{"TestWorkerRoute", "TestExecuteRule"} {
		lower := strings.ToLower(kind)
		for dir, path := range map[string]string{apiDir: typesFile(lower), betaDir: betaTypesFile(lower)} {
			overlay[filepath.Join(root, path)] = out.files[path]
			overlay[filepath.Join(root, dir, lower+"_deepcopy.go")] = fmt.Appendf(nil, `package %[2]s

import "k8s.io/apimachinery/pkg/runtime"

func (in *%[1]s) DeepCopyObject() runtime.Object     { out := *in; return &out }
func (in *%[1]sList) DeepCopyObject() runtime.Object { out := *in; return &out }
`, kind, filepath.Base(dir))
		}
	}
	overlay[filepath.Join(root, betaGroupVersionFile)] = out.files[betaGroupVersionFile]
	pkgs, err := packages.Load(&packages.Config{
		Mode:    packages.NeedName | packages.NeedTypes,
		Dir:     root,
		Overlay: overlay,
	}, "./"+betaDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 1 || pkgs[0].Types == nil {
		t.Fatalf("loaded %d packages", len(pkgs))
	}
	for _, e := range pkgs[0].Errors {
		t.Errorf("%s: %v", pkgs[0].ID, e)
	}
	for _, name := range []string{"TestWorkerRoute", "TestExecuteRuleList", "AddToScheme"} {
		if pkgs[0].Types.Scope().Lookup(name) == nil {
			t.Errorf("api/v1beta1 declares no %s", name)
		}
	}
}

func TestServeV1beta1Refuses(t *testing.T) {
	out := &outputs{files: map[string][]byte{
		typesFile("two"): []byte("package v1alpha1\n\n" + statusMarker + statusMarker),
		typesFile("bad"): []byte("package v1alpha1\n\n" + statusMarker + "type {\n"),
	}}
	for kind, want := range map[string]string{
		"Missing": "kflare-gen generates no types for Missing",
		"Two":     "Two's types hold 2 root types, want 1",
		"Bad":     "v1beta1: Bad:",
	} {
		if err := out.serveV1beta1(kind, testHeader); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("serveV1beta1(%s) = %v, want an error holding %q", kind, err, want)
		}
	}
}

// TestRunServesV1beta1 runs kflare-gen with its kind served as v1beta1, then
// without: the v1beta1 files it wrote go, and controller-gen's with them.
func TestRunServesV1beta1(t *testing.T) {
	root := testRepository(t)
	beta := []string{betaTypesFile("testkvnamespace"), betaGroupVersionFile}
	exists := func(path string) bool {
		_, err := os.Stat(filepath.Join(root, path))
		return err == nil
	}
	if err := run(writeConfig(t, runConfig+"v1beta1: [TestKVNamespace]\n"), committedSpec, root, boilerplate); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, path := range beta {
		if !exists(path) {
			t.Errorf("run with v1beta1 wrote no %s", path)
		}
	}
	src, err := os.ReadFile(filepath.Join(root, typesFile("testkvnamespace")))
	if err != nil || !bytes.Contains(src, []byte(storageVersionMarker)) {
		t.Errorf("the v1alpha1 types are the storage version: %v", err)
	}
	// controller-gen's deepcopy methods stay while a kind is served.
	if err := os.WriteFile(filepath.Join(root, betaDeepCopyFile), []byte("package v1beta1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(writeConfig(t, runConfig+"v1beta1: [TestKVNamespace]\n"), committedSpec, root, boilerplate); err != nil {
		t.Fatalf("run: %v", err)
	}
	if !exists(betaDeepCopyFile) {
		t.Errorf("run with v1beta1 removed %s", betaDeepCopyFile)
	}
	if err := run(writeConfig(t, runConfig), committedSpec, root, boilerplate); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, path := range append(beta, betaDeepCopyFile) {
		if exists(path) {
			t.Errorf("run without v1beta1 kept %s", path)
		}
	}
}
