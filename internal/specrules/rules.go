package main

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// notApplicable lists the rules that don't apply to the Go SDK, which the
// spec's Conformance section exempts from tagging.
var notApplicable = map[string]string{
	"A6b": "Go sessions always use s2s, a session transport (C5)",
	"R6d": "event iteration is optional, and Go doesn't offer it yet",
	"T11": "the on_retry callback is optional, and Go doesn't offer one yet",
}

var (
	chapterHeading = regexp.MustCompile(`^## ([A-Z])\. `)
	numberedRule   = regexp.MustCompile(`^(\d+)\. `)
	titleOnly      = regexp.MustCompile(`^\d+\. \*\*[^*]+\*\*\s*$`)
	letteredRule   = regexp.MustCompile(`^\s+- \*\*([a-z])\.`)
	tagLine        = regexp.MustCompile(`^\s*// spec: (\S+) (.+)$`)
	ruleID         = regexp.MustCompile(`^[A-Z]\d+[a-z]?$`)
)

// parseRules returns the rule IDs in spec.md, in order: each numbered rule in
// a lettered chapter, and each of its lettered sub-rules. A numbered rule
// that is only a title for its sub-rules states nothing to test, so the
// Conformance section doesn't require its own tag.
func parseRules(spec string) []string {
	var rules []string
	chapter, number := "", ""
	for line := range strings.SplitSeq(spec, "\n") {
		if m := chapterHeading.FindStringSubmatch(line); m != nil {
			chapter, number = m[1], ""
			continue
		}
		if strings.HasPrefix(line, "## ") {
			chapter = ""
			continue
		}
		if chapter == "" {
			continue
		}
		if m := numberedRule.FindStringSubmatch(line); m != nil {
			number = m[1]
			if !titleOnly.MatchString(line) {
				rules = append(rules, chapter+number)
			}
			continue
		}
		if m := letteredRule.FindStringSubmatch(line); m != nil && number != "" {
			rules = append(rules, chapter+number+m[1])
		}
	}
	return rules
}

// tag is one rule ID named by a `// spec: r1 ...` comment.
type tag struct {
	rule     string
	location string
}

// parseTags returns the rule IDs that a Go file's spec comments name, and
// comments that name another revision or a malformed ID. Only comments count,
// so a tag-shaped line inside a string literal doesn't.
func parseTags(path, src string) ([]tag, []string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, src, parser.ParseComments)
	if err != nil {
		return nil, nil, err
	}
	var tags []tag
	var malformed []string
	for _, group := range file.Comments {
		for _, comment := range group.List {
			fileTags, fileMalformed := parseTag(fmt.Sprintf("%s:%d", path, fset.Position(comment.Slash).Line), comment.Text)
			tags = append(tags, fileTags...)
			malformed = append(malformed, fileMalformed...)
		}
	}
	return tags, malformed, nil
}

// parseTag parses one comment, which names rules only if it is a tag.
func parseTag(location, comment string) ([]tag, []string) {
	m := tagLine.FindStringSubmatch(comment)
	if m == nil {
		return nil, nil
	}
	if m[1] != "r1" {
		return nil, []string{fmt.Sprintf("%s: revision %q, want r1", location, m[1])}
	}
	ids := strings.FieldsFunc(m[2], func(r rune) bool { return r == ',' || r == ' ' })
	tags := make([]tag, 0, len(ids))
	var malformed []string
	for _, id := range ids {
		if !ruleID.MatchString(id) {
			malformed = append(malformed, fmt.Sprintf("%s: %q is not a rule ID", location, id))
			continue
		}
		tags = append(tags, tag{rule: id, location: location})
	}
	return tags, malformed
}

// loadTags reads the spec comments in every Go test file under root, skipping
// the s2-specs submodule: the spec asks for tagged tests.
func loadTags(root string) ([]tag, []string, error) {
	var tags []tag
	var malformed []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (name == "s2-specs" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		fileTags, fileMalformed, err := parseTags(filepath.ToSlash(rel), string(src))
		if err != nil {
			return err
		}
		tags = append(tags, fileTags...)
		malformed = append(malformed, fileMalformed...)
		return nil
	})
	return tags, malformed, err
}

// report is the rule coverage of a set of tags.
type report struct {
	applicable int
	untagged   []string
	unknown    []string
}

func cover(rules []string, tags []tag, malformed []string) report {
	known := make(map[string]bool, len(rules))
	for _, rule := range rules {
		known[rule] = true
	}
	tagged := make(map[string]bool)
	r := report{unknown: malformed}
	for _, t := range tags {
		if !known[t.rule] {
			r.unknown = append(r.unknown, fmt.Sprintf("%s: %s is not a rule in spec.md", t.location, t.rule))
			continue
		}
		tagged[t.rule] = true
	}
	for _, rule := range rules {
		if _, skip := notApplicable[rule]; skip {
			continue
		}
		r.applicable++
		if !tagged[rule] {
			r.untagged = append(r.untagged, rule)
		}
	}
	sort.Strings(r.unknown)
	return r
}

// markdown renders the report, grouping untagged rules by chapter in spec
// order.
func (r report) markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Spec rule coverage (r1)\n\n%d of %d applicable rules have a tagged test.\n", r.applicable-len(r.untagged), r.applicable)
	if len(r.untagged) > 0 {
		b.WriteString("\nUntagged:\n\n")
		var chapter string
		var line []string
		flush := func() {
			if len(line) > 0 {
				fmt.Fprintf(&b, "- %s: %s\n", chapter, strings.Join(line, ", "))
			}
		}
		for _, rule := range r.untagged {
			if rule[:1] != chapter {
				flush()
				chapter, line = rule[:1], nil
			}
			line = append(line, rule)
		}
		flush()
	}
	if len(r.unknown) > 0 {
		b.WriteString("\nUnknown tags:\n\n")
		for _, u := range r.unknown {
			fmt.Fprintf(&b, "- %s\n", u)
		}
	}
	keys := make([]string, 0, len(notApplicable))
	for rule := range notApplicable {
		keys = append(keys, rule)
	}
	sort.Strings(keys)
	b.WriteString("\nNot applicable:\n\n")
	for _, rule := range keys {
		fmt.Fprintf(&b, "- %s: %s\n", rule, notApplicable[rule])
	}
	return b.String()
}
