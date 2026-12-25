/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

// Command releaseprep prepares a release as a maintainer's release pull
// request does (CONTRIBUTING.md, Releasing), or reports the CHANGELOG.md
// entries that have waited too long for one.
//
// With -version X.Y.Z it edits files, and nothing else: it never commits,
// tags or pushes. make release-prep runs it, then make helm.
//
//   - CHANGELOG.md's Unreleased becomes the section of vX.Y.Z, below an empty
//     Unreleased: the standard opening paragraph, upgrade command and
//     "Upgrading from" the release before, Unreleased's entries, and the
//     "Known limitations" of the release before. The words only the
//     maintainer can write are marked TODO(release-prep).
//   - Chart.yaml's version and appVersion, README.md's quickstart and the bug
//     report's version placeholder become X.Y.Z.
//
// X.Y.Z must be the next patch or the next minor release after Chart.yaml's
// version, and the next minor when Unreleased has a "Breaking changes" or a
// "Deprecated" heading (docs/versioning.md). It refuses any other version, and
// an empty Unreleased.
//
// With -waiting it prints the body of the "Unreleased is waiting" issue, or
// nothing: Unreleased's entries that have been on the branch for more than 7
// days under "Security", or more than 14 under any heading. An entry's age is
// that of its oldest line, by the commit that git blame finds for it, which
// follows a line moved within the file. The daily Unreleased is waiting
// workflow opens, edits or closes the issue from it.
//
// Run it from the repository's root.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The repository's paths, relative to its root.
const (
	chartPath     = "helm/kflare/Chart.yaml"
	changelogPath = "CHANGELOG.md"
	readmePath    = "README.md"
	bugReportPath = ".github/ISSUE_TEMPLATE/bug_report.yml"
)

// todo marks what the maintainer writes in the prepared section.
const todo = "TODO(release-prep)"

func main() {
	flags := flag.NewFlagSet("releaseprep", flag.ContinueOnError)
	root := flags.String("root", ".", "the repository's root")
	version := flags.String("version", "", "the release to prepare, X.Y.Z")
	waiting := flags.Bool("waiting", false, "print the issue about Unreleased entries that wait too long, or nothing")
	err := flags.Parse(os.Args[1:])
	if err == nil {
		switch {
		case *waiting && *version == "":
			var body string
			if body, err = waitingIssue(*root, time.Now()); err == nil {
				fmt.Print(body)
			}
		case *version != "" && !*waiting:
			err = prepare(*root, *version)
		default:
			err = errors.New("give either -version X.Y.Z or -waiting")
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "releaseprep:", err)
		os.Exit(1)
	}
}

// prepare edits the files of the repository at root for the release of
// version, once every edit is known to apply.
func prepare(root, version string) error {
	files := map[string]string{}
	for _, name := range []string{chartPath, changelogPath, readmePath, bugReportPath} {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			return err
		}
		files[name] = string(b)
	}
	edited, err := prepareFiles(files, version)
	if err != nil {
		return err
	}
	for name, content := range edited {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "Prepared v%s. Write what CHANGELOG.md's %d %s marks ask for, run make helm if you did "+
		"not run make release-prep, and review the diff: nothing is committed.\n", version,
		strings.Count(edited[changelogPath], todo), todo)
	return nil
}

// version is a release's X.Y.Z.
type version struct{ major, minor, patch int }

var versionNumberRE = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)$`)

func parseVersion(s string) (version, error) {
	m := versionNumberRE.FindStringSubmatch(s)
	if m == nil {
		return version{}, fmt.Errorf("version %q is not X.Y.Z", s)
	}
	var v version
	for i, p := range []*int{&v.major, &v.minor, &v.patch} {
		*p, _ = strconv.Atoi(m[i+1])
	}
	return v, nil
}

func (v version) String() string { return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch) }

// The keys of Chart.yaml, read as the release workflow reads them.
var (
	chartVersionRE = regexp.MustCompile(`(?m)^version:[ \t]*(\S+)[ \t]*$`)
	appVersionRE   = regexp.MustCompile(`(?m)^appVersion:[ \t]*"?([^"\s]+)"?[ \t]*$`)
	kubeVersionRE  = regexp.MustCompile(`(?m)^kubeVersion:[ \t]*"?>=[ \t]*(\d+\.\d+)`)
)

// unreleased returns the lines of changelog, and the index of its Unreleased
// heading and of the heading after its section.
func unreleased(changelog string) (lines []string, start, end int, err error) {
	lines = strings.Split(changelog, "\n")
	start, end = -1, len(lines)
	for i, line := range lines {
		if !strings.HasPrefix(line, "## ") {
			continue
		}
		if start >= 0 {
			end = i
			break
		}
		if strings.TrimSpace(line) == "## Unreleased" {
			start = i
		}
	}
	if start < 0 {
		return nil, 0, 0, errors.New("CHANGELOG.md has no Unreleased section")
	}
	return lines, start, end, nil
}

// hasHeading reports whether lines hold a "### " heading that starts with
// title, in any case.
func hasHeading(lines []string, title string) bool {
	for _, line := range lines {
		if strings.HasPrefix(strings.ToLower(line), strings.ToLower("### "+title)) {
			return true
		}
	}
	return false
}

// releaseVersion returns chart's version, and whether changelog's Unreleased
// needs a minor release, as docs/versioning.md says: a patch release makes no
// breaking change, and deprecations come in a minor release. Either can follow
// any other Unreleased.
func releaseVersion(changelog, chart string) (current version, needsMinor, breaking bool, err error) {
	m := chartVersionRE.FindStringSubmatch(chart)
	if m == nil {
		return current, false, false, fmt.Errorf("%s has no version", chartPath)
	}
	if current, err = parseVersion(m[1]); err != nil {
		return current, false, false, fmt.Errorf("%s: %w", chartPath, err)
	}
	lines, start, end, err := unreleased(changelog)
	if err != nil {
		return current, false, false, err
	}
	if strings.TrimSpace(strings.Join(lines[start+1:end], "")) == "" {
		return current, false, false, errors.New("CHANGELOG.md's Unreleased is empty: there is nothing to release")
	}
	body := lines[start+1 : end]
	breaking = hasHeading(body, "Breaking changes")
	return current, breaking || hasHeading(body, "Deprecated"), breaking, nil
}

// prepareFiles returns the files, by path, that the release of v changes,
// edited for it.
func prepareFiles(files map[string]string, v string) (map[string]string, error) {
	changelog, chart := files[changelogPath], files[chartPath]
	current, needsMinor, breaking, err := releaseVersion(changelog, chart)
	if err != nil {
		return nil, err
	}
	patch := version{current.major, current.minor, current.patch + 1}
	minor := version{current.major, current.minor + 1, 0}
	var next version
	switch {
	case v == minor.String():
		next = minor
	case v == patch.String() && needsMinor:
		return nil, fmt.Errorf("CHANGELOG.md's Unreleased has a \"Breaking changes\" or \"Deprecated\" heading, "+
			"which a patch release cannot carry (docs/versioning.md): the release after %s is %s, not %s",
			current, minor, v)
	case v == patch.String():
		next = patch
	default:
		return nil, fmt.Errorf("the release after %s is %s (a patch release) or %s (a minor release), not %s",
			current, patch, minor, v)
	}
	if regexp.MustCompile(`(?m)^## v` + regexp.QuoteMeta(v) + `(\s|$)`).MatchString(changelog) {
		return nil, fmt.Errorf("CHANGELOG.md has a section for v%s already", v)
	}
	kube := kubeVersionRE.FindStringSubmatch(chart)
	if kube == nil || appVersionRE.FindString(chart) == "" {
		return nil, fmt.Errorf("%s has no appVersion, or no kubeVersion of the form \">=X.Y\"", chartPath)
	}

	edited := map[string]string{changelogPath: releaseChangelog(changelog, current, next, kube[1], breaking)}
	cur := current.String()
	edited[chartPath] = appVersionRE.ReplaceAllLiteralString(
		chartVersionRE.ReplaceAllLiteralString(chart, "version: "+v), `appVersion: "`+v+`"`)
	// The quickstart installs the chart, then applies the example at the
	// release's tag.
	if edited[readmePath], err = replaceAll(files[readmePath], readmePath,
		"--version "+cur+" ", "--version "+v+" ",
		"/kflare/v"+cur+"/", "/kflare/v"+v+"/"); err != nil {
		return nil, err
	}
	if edited[bugReportPath], err = replaceAll(files[bugReportPath], bugReportPath,
		`placeholder: "`+cur+`"`, `placeholder: "`+v+`"`); err != nil {
		return nil, err
	}
	return edited, nil
}

// replaceAll replaces each old string in content, from pairs of old and new
// strings, and fails if one is not there.
func replaceAll(content, name string, oldNew ...string) (string, error) {
	for i := 0; i < len(oldNew); i += 2 {
		if !strings.Contains(content, oldNew[i]) {
			return "", fmt.Errorf("%s has no %q to change", name, oldNew[i])
		}
		content = strings.ReplaceAll(content, oldNew[i], oldNew[i+1])
	}
	return content, nil
}

var (
	releaseHeadingRE = regexp.MustCompile(`^## v(\d+\.\d+\.\d+)(\s|$)`)
	unchangedRE      = regexp.MustCompile(`^(v\d+\.\d+\.\d+)'s, unchanged\.`)
)

// releaseChangelog returns changelog with its Unreleased entries moved to the
// section of next, the release after current, below an empty Unreleased.
// kube is the oldest Kubernetes minor the release supports, and breaking
// whether Unreleased lists breaking changes.
func releaseChangelog(changelog string, current, next version, kube string, breaking bool) string {
	lines, start, end, _ := unreleased(changelog)
	body := lines[start+1 : end]
	for len(body) > 0 && strings.TrimSpace(body[0]) == "" {
		body = body[1:]
	}
	for len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "" {
		body = body[:len(body)-1]
	}

	releases := 0
	for _, line := range lines {
		if releaseHeadingRE.MatchString(line) {
			releases++
		}
	}
	prev, v := "v"+current.String(), next.String()
	upgrading := fmt.Sprintf("[Upgrading from %s](#upgrading-from-%s)", prev, strings.ReplaceAll(prev, ".", ""))
	manifests := fmt.Sprintf("**Manifests and Helm values written for %s apply unchanged**: read %s.", prev, upgrading)
	if breaking {
		manifests = fmt.Sprintf("**%s: whether manifests and Helm values written for %s apply unchanged**: read the "+
			"breaking changes below, and %s.", todo, prev, upgrading)
	}

	section := []string{"## v" + v + " (alpha)", ""}
	section = append(section, wrap(fmt.Sprintf("The %s alpha release of kflare: the API is still `v1alpha1`, and it "+
		"needs Kubernetes %s or newer. %s: what the release does, in a sentence. %s", ordinal(releases+1), kube, todo,
		manifests), "")...)
	section = append(section, "", "```sh",
		"helm upgrade kflare oci://ghcr.io/jonathangraniero/charts/kflare --version "+v+" -n kflare-system \\",
		"  --values kflare-values.yaml", "```", "")
	section = append(section, wrap("Use the namespace you installed into. The image is "+
		"`ghcr.io/jonathangraniero/kflare:"+v+"`, for `linux/amd64` and `linux/arm64`. The deploy guide's "+
		"[Verifying a release](docs/deploy.md#verifying-a-release) checks both signatures before you install. To "+
		"install kflare for the first time, follow the "+
		"[README's quickstart](README.md#quickstart-expose-a-service-through-a-cloudflare-tunnel).", "")...)
	if !hasHeading(body, "Upgrading from") {
		section = append(section, "", "### Upgrading from "+prev, "")
		section = append(section, wrap("- "+todo+": what to do before and after the upgrade, in order, such as "+
			"\"**No manifest or values changes.** The CRDs and the controller's permissions are the same as "+
			prev+"'s\"", "  ")...)
	}
	section = append(section, "")
	section = append(section, body...)
	if limits := knownLimitations(lines[end:]); limits != "" && !hasHeading(body, "Known limitations") {
		section = append(section, "", "### Known limitations", "", limits+
			"'s, unchanged. [ARCHITECTURE.md](ARCHITECTURE.md#known-limitations) explains each.")
	}

	out := append(append(append([]string{}, lines[:start+1]...), ""), section...)
	out = append(out, "")
	return strings.Join(append(out, lines[end:]...), "\n")
}

// knownLimitations returns the release whose known limitations the newest
// release in lines has: the one its "Known limitations" says are unchanged,
// or its own.
func knownLimitations(lines []string) string {
	release := ""
	for i, line := range lines {
		if m := releaseHeadingRE.FindStringSubmatch(line); m != nil {
			release = "v" + m[1]
		}
		if release == "" || !strings.HasPrefix(line, "### Known limitations") {
			continue
		}
		for _, next := range lines[i+1:] {
			if strings.TrimSpace(next) != "" {
				if m := unchangedRE.FindStringSubmatch(next); m != nil {
					return m[1]
				}
				break
			}
		}
		return release
	}
	return ""
}

// lineLength is the length CHANGELOG.md wraps its lines at.
const lineLength = 120

// wrap breaks text into lines of at most lineLength, at spaces but within a
// link's text, as CHANGELOG.md does, and indents every line but the first.
func wrap(text, indent string) []string {
	var words []string
	inLink := false
	for word := range strings.FieldsSeq(text) {
		if inLink {
			words[len(words)-1] += " " + word
		} else {
			words = append(words, word)
		}
		// The last bracket of a word that has one opens a link's text or ends it.
		if opened, closed := strings.LastIndex(word, "["), strings.LastIndex(word, "]"); opened != closed {
			inLink = opened > closed
		}
	}
	var lines []string
	line := ""
	for _, word := range words {
		switch {
		case line == "":
			line = word
		case len(line)+1+len(word) > lineLength:
			lines = append(lines, line)
			line = indent + word
		default:
			line += " " + word
		}
	}
	return append(lines, line)
}

// ordinal spells n, from 1 to 99, as an ordinal number.
func ordinal(n int) string {
	units := []string{"", "first", "second", "third", "fourth", "fifth", "sixth", "seventh", "eighth", "ninth", "tenth",
		"eleventh", "twelfth", "thirteenth", "fourteenth", "fifteenth", "sixteenth", "seventeenth", "eighteenth",
		"nineteenth"}
	tens := []string{"", "", "twent", "thirt", "fort", "fift", "sixt", "sevent", "eight", "ninet"}
	switch {
	case n < 1 || n > 99:
		// shortcut: not spelled past the ninety-ninth release; spell it here if kflare gets there.
		return strconv.Itoa(n) + "th"
	case n < 20:
		return units[n]
	case n%10 == 0:
		return tens[n/10] + "ieth"
	default:
		return tens[n/10] + "y-" + units[n%10]
	}
}

// The ages after which an Unreleased entry waits too long for a release.
const (
	day           = 24 * time.Hour
	securityLimit = 7 * day
	entryLimit    = 14 * day
)

// entry is one of Unreleased's entries.
type entry struct {
	// heading is the "### " heading it is under.
	heading string
	// text is its first line.
	text string
	// since is when its oldest line was committed.
	since time.Time
}

// waitingIssue returns the body of the issue about the entries of
// CHANGELOG.md's Unreleased, at HEAD in the repository at root, that have
// waited too long at now, or "" if none has.
func waitingIssue(root string, now time.Time) (string, error) {
	shallow, err := git(root, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(shallow) != "false" {
		return "", errors.New("the clone is shallow, which dates every older line by its oldest commit: " +
			"fetch the whole history")
	}
	blame, err := git(root, "blame", "-w", "-M", "--line-porcelain", "HEAD", "--", changelogPath)
	if err != nil {
		return "", err
	}
	lines, times, err := parseBlame(blame)
	if err != nil {
		return "", err
	}
	return waitingBody(unreleasedEntries(lines, times), now), nil
}

// git runs git in the repository at root and returns its output.
func git(root string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", root}, args...)...).Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(exit.Stderr)))
	}
	return string(out), err
}

// parseBlame returns the lines of the file that git blame --line-porcelain
// printed, and the committer time of each.
func parseBlame(blame string) (lines []string, times []time.Time, err error) {
	var committed time.Time
	for line := range strings.Lines(blame) {
		line = strings.TrimSuffix(line, "\n")
		if content, ok := strings.CutPrefix(line, "\t"); ok {
			lines, times = append(lines, content), append(times, committed)
			continue
		}
		if unix, ok := strings.CutPrefix(line, "committer-time "); ok {
			seconds, err := strconv.ParseInt(unix, 10, 64)
			if err != nil {
				return nil, nil, fmt.Errorf("git blame: committer-time %q: %w", unix, err)
			}
			committed = time.Unix(seconds, 0)
		}
	}
	return lines, times, nil
}

// unreleasedEntries returns the entries of the Unreleased section in lines,
// each dated by the oldest of times, those of its lines. An entry is a list
// item, with the lines it wraps onto and those indented below it, or a
// paragraph.
func unreleasedEntries(lines []string, times []time.Time) []entry {
	var (
		entries    []entry
		in         bool
		heading    string
		afterBreak = true
	)
	for i, line := range lines {
		if strings.HasPrefix(line, "## ") {
			if in {
				break
			}
			in = strings.TrimSpace(line) == "## Unreleased"
			continue
		}
		if !in {
			continue
		}
		switch {
		case strings.HasPrefix(line, "### "):
			heading, afterBreak = strings.TrimSpace(strings.TrimPrefix(line, "### ")), true
		case strings.TrimSpace(line) == "":
			afterBreak = true
		case len(entries) == 0 || strings.HasPrefix(line, "- ") || afterBreak && !strings.HasPrefix(line, " "):
			text := strings.TrimSpace(strings.TrimPrefix(line, "- "))
			entries, afterBreak = append(entries, entry{heading: heading, text: text, since: times[i]}), false
		default:
			if last := &entries[len(entries)-1]; times[i].Before(last.since) {
				last.since = times[i]
			}
			afterBreak = false
		}
	}
	return entries
}

// waitingBody returns the issue's body for the entries that have waited too
// long at now, or "" if none has.
func waitingBody(entries []entry, now time.Time) string {
	var b strings.Builder
	for _, e := range entries {
		limit := entryLimit
		if strings.EqualFold(e.heading, "Security") {
			limit = securityLimit
		}
		age := now.Sub(e.since)
		if age <= limit {
			continue
		}
		heading := e.heading
		if heading == "" {
			heading = "Unreleased"
		}
		// A day begun counts, so that no entry past its limit shows the limit.
		fmt.Fprintf(&b, "- **%s**, %d days, since %s: %s\n", heading, (age+day-1)/day,
			e.since.UTC().Format(time.DateOnly), e.text)
	}
	if b.Len() == 0 {
		return ""
	}
	return fmt.Sprintf("CHANGELOG.md's Unreleased holds entries that have waited longer for a release than they "+
		"should: more than %d days for one under Security, %d for any other.\n\n%s\nPrepare the release with "+
		"`make release-prep VERSION=X.Y.Z`, as CONTRIBUTING.md's Releasing says. The Unreleased is waiting "+
		"workflow edits this issue every day while an entry waits, and closes it once none does.\n",
		securityLimit/day, entryLimit/day, b.String())
}
