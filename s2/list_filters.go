package s2

import (
	"fmt"
	"strings"
)

// validateListFilters validates a list call's prefix, start_after and limit.
// check returns why a value is invalid, or "" if it is valid. Empty values
// are always valid.
func validateListFilters(resource, prefix, startAfter string, limit *int, check func(string) string) error {
	if limit != nil && *limit < 0 {
		return newValidationError(fmt.Sprintf("%s limit must not be negative", resource))
	}
	for _, filter := range []struct{ name, value string }{{"prefix", prefix}, {"start_after", startAfter}} {
		if filter.value == "" {
			continue
		}
		if problem := check(filter.value); problem != "" {
			return newValidationError(fmt.Sprintf("%s %s %s", resource, filter.name, problem))
		}
	}
	return nil
}

func basinNameFilterProblem(value string) string {
	if len(value) > 48 {
		return "must not exceed 48 bytes in length"
	}
	if !isLowerAlnum(value[0]) {
		return "must begin with a lowercase letter or number"
	}
	for i := range len(value) {
		if !isLowerAlnum(value[i]) && value[i] != '-' {
			return "must contain only lowercase letters, numbers, and hyphens"
		}
	}
	return ""
}

func streamNameFilterProblem(value string) string {
	if len(value) > maxStreamNameBytes {
		return fmt.Sprintf("must not exceed %d bytes in length", maxStreamNameBytes)
	}
	if strings.ContainsRune(value, 0) {
		return "must not contain NUL bytes"
	}
	return ""
}

func accessTokenIDFilterProblem(value string) string {
	if len(value) > 96 {
		return "must not exceed 96 bytes in length"
	}
	if strings.ContainsRune(value, 0) {
		return "must not contain NUL bytes"
	}
	return ""
}

func networkPolicySlugFilterProblem(value string) string {
	if len(value) > 96 {
		return "must not exceed 96 bytes in length"
	}
	for i := range len(value) {
		c := value[i]
		if !isLowerAlnum(c) && (c < 'A' || c > 'Z') && c != '-' && c != '_' {
			return "must contain only ASCII letters, numbers, hyphens, and underscores"
		}
	}
	return ""
}

func isLowerAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}
