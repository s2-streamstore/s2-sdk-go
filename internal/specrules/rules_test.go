package main

import (
	"reflect"
	"strings"
	"testing"
)

const testSpec = `# SDK spec

## Terms

1. **Not a rule.** Lists outside lettered chapters are skipped.

## C. Client

1. **Construction.** Text.
2. **Pooling.** Text.
   - **a. Limit.** Text.
   - **b.** Text.
3. **Names.** Text.

## Settings and constants

1. **Not a rule either.**

## A. Appending

1. **Validation.** Text.
5. **Sessions.**
   - **a.** Text.
6. **Outcomes.** Text.
   - **a.** Text.
   - **b.** Text.
`

func TestParseRules(t *testing.T) {
	got := parseRules(testSpec)
	want := []string{"C1", "C2", "C2a", "C2b", "C3", "A1", "A5a", "A6", "A6a", "A6b"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestParseTags(t *testing.T) {
	// TAG stands in for the comment prefix, so this file holds no tags of
	// its own, and BQ for a backtick. Tags inside strings don't count.
	src := strings.NewReplacer("TAG", "// spec:", "BQ", "`").Replace(`package s2

TAG r1 C1, C2a
func TestA(t *testing.T) {
	_ = "TAG r1 C3"
	_ = BQ
TAG r1 C3
BQ
}

TAG r1 A6a
TAG r2 C3
TAG r1 c2, A1
// not a tag: spec: r1 C3
`)
	tags, malformed, err := parseTags("s2/a_test.go", src)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(tags))
	for _, tag := range tags {
		got = append(got, tag.rule+"@"+tag.location)
	}
	want := []string{"C1@s2/a_test.go:3", "C2a@s2/a_test.go:3", "A6a@s2/a_test.go:11", "A1@s2/a_test.go:13"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("tags: got %v, want %v", got, want)
	}
	wantMalformed := []string{
		`s2/a_test.go:12: revision "r2", want r1`,
		`s2/a_test.go:13: "c2" is not a rule ID`,
	}
	if !reflect.DeepEqual(malformed, wantMalformed) {
		t.Errorf("malformed: got %q, want %q", malformed, wantMalformed)
	}
}

func TestCover(t *testing.T) {
	rules := parseRules(testSpec)
	tags := []tag{
		{rule: "C1", location: "a.go:1"},
		{rule: "C2a", location: "a.go:2"},
		{rule: "A6", location: "b.go:1"},
		{rule: "Z9", location: "b.go:2"},
	}
	r := cover(rules, tags, nil)
	// A6b is not applicable, so 9 of the 10 rules count.
	if r.applicable != 9 {
		t.Errorf("applicable: got %d, want 9", r.applicable)
	}
	if want := []string{"C2", "C2b", "C3", "A1", "A5a", "A6a"}; !reflect.DeepEqual(r.untagged, want) {
		t.Errorf("untagged: got %v, want %v", r.untagged, want)
	}
	if want := []string{"b.go:2: Z9 is not a rule in spec.md"}; !reflect.DeepEqual(r.unknown, want) {
		t.Errorf("unknown: got %v, want %v", r.unknown, want)
	}
	text := r.markdown()
	for _, want := range []string{"3 of 9 applicable rules", "- C: C2, C2b, C3\n", "- A: A1, A5a, A6a\n", "- A6b: "} {
		if !strings.Contains(text, want) {
			t.Errorf("markdown is missing %q:\n%s", want, text)
		}
	}
}
