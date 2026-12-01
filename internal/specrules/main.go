// Command specrules reports which s2-specs SDK rules have a Go test tagged
// with their ID (`// spec: r1 <ID>`), as the spec's Conformance section
// requires. It fails while any applicable rule is untagged or a tag names an
// unknown rule.
package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	specPath := flag.String("spec", "s2-specs/sdk/spec.md", "path to the SDK spec")
	root := flag.String("root", ".", "directory to scan for Go files")
	flag.Parse()
	if err := run(*specPath, *root); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(specPath, root string) error {
	spec, err := os.ReadFile(specPath)
	if err != nil {
		return err
	}
	rules := parseRules(string(spec))
	if len(rules) == 0 {
		return fmt.Errorf("found no rules in %s", specPath)
	}
	tags, malformed, err := loadTags(root)
	if err != nil {
		return err
	}
	r := cover(rules, tags, malformed)
	text := r.markdown()
	fmt.Print(text)
	if summary := os.Getenv("GITHUB_STEP_SUMMARY"); summary != "" {
		if err := os.WriteFile(summary, []byte(text), 0o644); err != nil {
			return err
		}
	}
	if len(r.untagged) > 0 || len(r.unknown) > 0 {
		return fmt.Errorf("%d rule(s) untagged, %d unknown tag(s)", len(r.untagged), len(r.unknown))
	}
	return nil
}
