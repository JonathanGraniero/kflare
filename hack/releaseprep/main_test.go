/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// repoRoot is the repository's root, from this package's directory.
const repoRoot = "../.."

// fenced turns three single quotes in s into a Markdown code fence's three
// backticks, and a tilde into a backtick, which a raw string cannot hold.
func fenced(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "'''", "```"), "~", "`")
}

// changelogHead is CHANGELOG.md's opening, up to its Unreleased heading.
const changelogHead = `# Changelog

kflare follows [semantic versioning](https://semver.org).

## Unreleased
`

// v063 is the release before the one the tests prepare, as CHANGELOG.md has
// it, with the releases before it.
var v063 = fenced(`## v0.6.3 (alpha)

The thirteenth alpha release of kflare: the API is still ~v1alpha1~.

### Known limitations

v0.6.0's, unchanged. [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.
` + strings.Repeat("\n## v0.0.1 (alpha)\n\nAn older release.\n", 12))

// unreleasedBody is Unreleased's entries, as v0.6.4's were.
var unreleasedBody = fenced(`
### Security

- **The controller is built with ~golang.org/x/net~ v0.64.0**, which fixes
  [GO-2026-7051](https://pkg.go.dev/vuln/GO-2026-7051).

### Fixes

- **An API token stored with a trailing newline now works.**

`)

var chart = `apiVersion: v2
name: kflare
version: 0.6.3
appVersion: "0.6.3"
kubeVersion: ">=1.34.0-0"
annotations:
  artifacthub.io/images: |
    - image: ghcr.io/jonathangraniero/kflare:0.6.3
`

var readme = fenced(`'''sh
helm install kflare oci://ghcr.io/jonathangraniero/charts/kflare \
  --version 0.6.3 --namespace kflare --create-namespace
curl -sSL https://raw.githubusercontent.com/JonathanGraniero/kflare/v0.6.3/examples/expose-a-service/a.yaml
'''
`)

const bugReport = `      label: kflare version
      placeholder: "0.6.3"
`

// files returns the repository's files with changelog as CHANGELOG.md.
func files(changelog string) map[string]string {
	return map[string]string{
		changelogPath: changelog, chartPath: chart, readmePath: readme, bugReportPath: bugReport,
	}
}

// v064 is the section prepareFiles writes for v0.6.4, as #237 did by hand
// but for the maintainer's own words.
var v064 = fenced(`## v0.6.4 (alpha)

The fourteenth alpha release of kflare: the API is still ~v1alpha1~, and it needs Kubernetes 1.34 or newer.
TODO(release-prep): what the release does, in a sentence. **Manifests and Helm values written for v0.6.3 apply
unchanged**: read [Upgrading from v0.6.3](#upgrading-from-v063).

'''sh
helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version 0.6.4 -n kflare-system \
  --values kflare-values.yaml
'''

Use the namespace you installed into. The image is ~ghcr.io/jonathangraniero/kflare:0.6.4~, for ~linux/amd64~ and
~linux/arm64~. The deploy guide's [Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures
before you install. To install kflare for the first time, follow the
[README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).

### Upgrading from v0.6.3

- TODO(release-prep): what to do before and after the upgrade, in order, such as "**No manifest or values changes.** The
  CRDs and the controller's permissions are the same as v0.6.3's"

### Security

- **The controller is built with ~golang.org/x/net~ v0.64.0**, which fixes
  [GO-2026-7051](https://pkg.go.dev/vuln/GO-2026-7051).

### Fixes

- **An API token stored with a trailing newline now works.**

### Known limitations

v0.6.0's, unchanged. [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.
`)

func TestPrepareFiles(t *testing.T) {
	edited, err := prepareFiles(files(changelogHead+unreleasedBody+v063), "0.6.4")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		changelogPath: changelogHead + "\n" + v064 + "\n" + v063,
		chartPath: strings.Replace(strings.Replace(chart, "version: 0.6.3", "version: 0.6.4", 1),
			`"0.6.3"`, `"0.6.4"`, 1),
		readmePath:    strings.ReplaceAll(readme, "0.6.3", "0.6.4"),
		bugReportPath: strings.ReplaceAll(bugReport, "0.6.3", "0.6.4"),
	}
	for name, content := range want {
		if edited[name] != content {
			t.Errorf("%s:\n%s\nwant:\n%s", name, edited[name], content)
		}
	}
	// The image's annotation is make helm's to write.
	if !strings.Contains(edited[chartPath], "kflare:0.6.3") {
		t.Errorf("Chart.yaml's annotations changed:\n%s", edited[chartPath])
	}
}

func TestPrepareFilesMinorRelease(t *testing.T) {
	breaking := changelogHead + "\n### Breaking changes\n\n- `DNSRecord`: a field removed.\n\n" +
		"### Known limitations\n\nNew ones.\n\n" + v063
	edited, err := prepareFiles(files(breaking), "0.7.0")
	if err != nil {
		t.Fatal(err)
	}
	section := edited[changelogPath]
	for _, want := range []string{
		"## Unreleased\n\n## v0.7.0 (alpha)\n",
		"### Breaking changes\n\n- `DNSRecord`: a field removed.\n\n### Known limitations\n\nNew ones.\n\n## v0.6.3",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("CHANGELOG.md has no %q:\n%s", want, section)
		}
	}
	opening := "**TODO(release-prep): whether manifests and Helm values written for v0.6.3 apply unchanged**: read the " +
		"breaking changes below, and [Upgrading from v0.6.3](#upgrading-from-v063)."
	if !strings.Contains(strings.ReplaceAll(section, "\n", " "), opening) {
		t.Errorf("CHANGELOG.md's v0.7.0 does not open with %q:\n%s", opening, section)
	}
	if n := strings.Count(section, "### Known limitations"); n != 2 {
		t.Errorf("%d Known limitations headings, want Unreleased's and v0.6.3's:\n%s", n, section)
	}
}

// TestPrepareFilesFeaturesOnlyMinor prepares a minor release whose
// Unreleased has no breaking change, as the minor release train makes one.
func TestPrepareFilesFeaturesOnlyMinor(t *testing.T) {
	edited, err := prepareFiles(files(changelogHead+unreleasedBody+v063), "0.7.0")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.NewReplacer("v0.6.4", "v0.7.0", "0.6.4", "0.7.0").Replace(v064)
	if got := edited[changelogPath]; got != changelogHead+"\n"+want+"\n"+v063 {
		t.Errorf("CHANGELOG.md:\n%s\nwant v0.6.4's section as v0.7.0:\n%s", got, want)
	}
	if !strings.Contains(edited[chartPath], "version: 0.7.0") {
		t.Errorf("Chart.yaml:\n%s", edited[chartPath])
	}
}

// nextRelease is in the error for a version that is neither the next patch
// nor the next minor release.
const nextRelease = "the release after 0.6.3 is 0.6.4 (a patch release) or 0.7.0 (a minor release)"

// patchRefused is in the error for a patch release of breaking changes or a
// deprecation.
const patchRefused = "which a patch release cannot carry (docs/versioning.md): the release after 0.6.3 is 0.7.0, " +
	"not 0.6.4"

func TestPrepareFilesRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, version, changelog, want string
		edit                           func(map[string]string)
	}{
		{"a patch release with breaking changes", "0.6.4", changelogHead + "\n### Breaking changes\n\n- One.\n\n" + v063,
			patchRefused, nil},
		{"a patch release with a deprecation", "0.6.4", changelogHead + "\n### Deprecated\n\n- One.\n\n" + v063,
			patchRefused, nil},
		{"a patch release with breaking changes in another case", "0.6.4",
			changelogHead + "\n### Breaking Changes\n\n- One.\n\n" + v063, patchRefused, nil},
		{"a patch that skips one", "0.6.5", changelogHead + unreleasedBody + v063, nextRelease, nil},
		{"a minor that skips one", "0.8.0", changelogHead + unreleasedBody + v063, nextRelease, nil},
		{"a major release", "1.0.0", changelogHead + unreleasedBody + v063, nextRelease, nil},
		{"a version that is not X.Y.Z", "v0.6.4", changelogHead + unreleasedBody + v063, nextRelease, nil},
		{"an empty Unreleased", "0.6.4", changelogHead + "\n\n" + v063, "Unreleased is empty", nil},
		{"no Unreleased", "0.6.4", "# Changelog\n\n" + v063, "no Unreleased section", nil},
		{"a section that exists", "0.6.4", changelogHead + unreleasedBody + "## v0.6.4 (alpha)\n\n" + v063,
			"has a section for v0.6.4 already", nil},
		{"a README without the version", "0.6.4", changelogHead + unreleasedBody + v063, `README.md has no "/kflare/v0.6.3/"`,
			func(f map[string]string) { f[readmePath] = strings.ReplaceAll(f[readmePath], "/v0.6.3/", "/main/") }},
		{"a bug report without the version", "0.6.4", changelogHead + unreleasedBody + v063, "bug_report.yml has no",
			func(f map[string]string) { f[bugReportPath] = "" }},
		{"a chart without kubeVersion", "0.6.4", changelogHead + unreleasedBody + v063, "no kubeVersion",
			func(f map[string]string) { f[chartPath] = strings.ReplaceAll(chart, "kubeVersion", "kube") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := files(tc.changelog)
			if tc.edit != nil {
				tc.edit(f)
			}
			if _, err := prepareFiles(f, tc.version); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want one with %q", err, tc.want)
			}
		})
	}
}

// TestPrepareRepository prepares the release after the repository's last,
// so that a change to the files it edits that it no longer finds its way
// in fails here rather than at the release.
func TestPrepareRepository(t *testing.T) {
	f := map[string]string{}
	for _, name := range []string{chartPath, changelogPath, readmePath, bugReportPath} {
		b, err := os.ReadFile(filepath.Join(repoRoot, name))
		if err != nil {
			t.Fatal(err)
		}
		f[name] = string(b)
	}
	current, needsMinor, _, err := releaseVersion(f[changelogPath], f[chartPath])
	if err != nil && strings.Contains(err.Error(), "Unreleased is empty") {
		t.Skip("nothing to release:", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	versions := []version{{current.major, current.minor + 1, 0}}
	if !needsMinor {
		versions = append(versions, version{current.major, current.minor, current.patch + 1})
	}
	for _, v := range versions {
		edited, err := prepareFiles(f, v.String())
		if err != nil {
			t.Fatalf("%s: %v", v, err)
		}
		for name, content := range edited {
			if content == f[name] {
				t.Errorf("%s: %s is unchanged", v, name)
			}
		}
	}
}

// TestWrap checks that a line breaks at a space but within a link's text, and
// that a bracket that opens no link does not keep the rest on one line.
func TestWrap(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("word ", 23)) // 114 characters
	for text, want := range map[string][]string{
		long + " [a link](x.md) after": {long, "  [a link](x.md) after"},
		"[note] " + long + " and more": {"[note] " + strings.TrimSuffix(long, " word"), "  word and more"},
	} {
		if got := wrap(text, "  "); !slices.Equal(got, want) {
			t.Errorf("wrap(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestOrdinal(t *testing.T) {
	for n, want := range map[int]string{
		1: "first", 12: "twelfth", 16: "sixteenth", 20: "twentieth", 21: "twenty-first", 33: "thirty-third",
		40: "fortieth", 99: "ninety-ninth",
	} {
		if got := ordinal(n); got != want {
			t.Errorf("ordinal(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestParseBlame(t *testing.T) {
	blame := "1f2e3d4c 1 1 2\nauthor A\ncommitter-time 1765800000\nsummary s\nfilename CHANGELOG.md\n" +
		"\t# Changelog\n" +
		"1f2e3d4c 2 2\nauthor A\ncommitter-time 1765800000\nfilename CHANGELOG.md\n\t\n" +
		"9a8b7c6d 5 3 1\nauthor B\ncommitter-time 1766000000\nfilename CHANGELOG.md\n\t\tindented\n"
	lines, times, err := parseBlame(blame)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"# Changelog", "", "\tindented"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Errorf("lines %q, want %q", lines, want)
	}
	if !times[1].Equal(time.Unix(1765800000, 0)) || !times[2].Equal(time.Unix(1766000000, 0)) {
		t.Errorf("times %v", times)
	}
}

func TestWaiting(t *testing.T) {
	now := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
	ago := func(days int) time.Time { return now.Add(-time.Duration(days) * day) }
	// Each line of Unreleased, and the day it was committed.
	changelog := []struct {
		line string
		at   time.Time
	}{
		{"# Changelog", ago(100)},
		{"", ago(100)},
		{"## Unreleased", ago(100)},
		{"", ago(100)},
		{"### Security", ago(8)},
		{"", ago(8)},
		{"- **A fix for a vulnerability**, which wraps", ago(2)},
		{"  onto a line committed 8 days ago.", ago(8)},
		{"- **Another**, 7 days old.", ago(7)},
		{"", ago(2)},
		{"### Added", ago(20)},
		{"", ago(20)},
		{"- **A field**, 15 days old,", ago(15)},
		{"  with an example:", ago(15)},
		{"", ago(15)},
		{"  ```sh", ago(15)},
		{"  kubectl apply", ago(15)},
		{"  ```", ago(15)},
		{"- **A kind**, 14 days old.", ago(14)},
		{"", ago(14)},
		{"A paragraph, 30 days old,", ago(30)},
		{"which wraps.", ago(30)},
		{"", ago(14)},
		{"## v0.6.5 (alpha)", ago(100)},
		{"", ago(100)},
		{"- Released, 100 days old.", ago(100)},
	}
	lines, times := make([]string, 0, len(changelog)), make([]time.Time, 0, len(changelog))
	for _, l := range changelog {
		lines, times = append(lines, l.line), append(times, l.at)
	}
	entries := unreleasedEntries(lines, times)
	if len(entries) != 5 {
		t.Fatalf("%d entries, want 5: %+v", len(entries), entries)
	}
	body := waitingBody(entries, now)
	for _, want := range []string{
		"- **Security**, 8 days, since 2026-12-16: **A fix for a vulnerability**, which wraps\n",
		"- **Added**, 15 days, since 2026-12-09: **A field**, 15 days old,\n",
		"- **Added**, 30 days, since 2026-11-24: A paragraph, 30 days old,\n",
		"make release-prep VERSION=X.Y.Z",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the body has no %q:\n%s", want, body)
		}
	}
	for _, notWant := range []string{"Another", "A kind", "Released", "kubectl"} {
		if strings.Contains(body, notWant) {
			t.Errorf("the body has %q:\n%s", notWant, body)
		}
	}
	if got := waitingBody(entries[1:2], now.Add(time.Hour)); !strings.Contains(got, "**Security**, 8 days") {
		t.Errorf("an hour past its 7 days, the body is %q, want 8 days", got)
	}
	if got := waitingBody(entries, ago(30).Add(7*day)); got != "" {
		t.Errorf("a week after the oldest entry, the body is %q, want none", got)
	}
}

// TestWaitingRepository runs the check on the repository's own history,
// when the clone has it.
func TestWaitingRepository(t *testing.T) {
	if out, err := git(repoRoot, "rev-parse", "--is-shallow-repository"); err != nil || strings.TrimSpace(out) != "false" {
		t.Skip("not a whole clone:", out, err)
	}
	if _, err := waitingIssue(repoRoot, time.Now()); err != nil {
		t.Fatal(err)
	}
}
