package s2

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

// The server may add kinds to the externally tagged unions it returns. These
// decoders keep an unrecognized kind's tag in Unknown instead of leaving every
// field unset (spec F2). A union holding an unrecognized kind cannot be sent.
// Decoding null leaves a value unchanged, as encoding/json advises.

// decodeOpenUnion decodes an externally tagged union: an object with exactly
// one key, the kind's tag, or a bare string naming a kind with no data, as
// the Rust SDK accepts. A known kind decodes into plain, the union's fields
// with no methods. An unknown kind's tag goes in unknown.
func decodeOpenUnion(data []byte, plain any, unknown *string, emptyUnknown *bool, known ...string) error {
	var bare string
	if json.Unmarshal(data, &bare) == nil {
		if slices.Contains(known, bare) {
			return fmt.Errorf("union kind %q needs a value", bare)
		}
		*unknown = bare
		if emptyUnknown != nil && bare == "" {
			*emptyUnknown = true
		}
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if len(fields) != 1 {
		return fmt.Errorf("union %s must have exactly one kind", data)
	}
	for tag, value := range fields {
		if !slices.Contains(known, tag) {
			*unknown = tag
			if emptyUnknown != nil && tag == "" {
				*emptyUnknown = true
			}
			return nil
		}
		if isJSONNull(value) {
			return fmt.Errorf("union kind %q has no value", tag)
		}
	}
	return json.Unmarshal(data, plain)
}

func unknownVariantError(union, tag string) error {
	return newValidationError(fmt.Sprintf("unrecognized %s variant %q cannot be sent", union, tag))
}

func (r *ResourceSet) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		return nil
	}
	*r = ResourceSet{}
	type plain ResourceSet
	return decodeOpenUnion(data, (*plain)(r), &r.Unknown, &r.emptyUnknown, "exact", "prefix")
}

func (r ResourceSet) MarshalJSON() ([]byte, error) {
	if r.emptyUnknown || r.Unknown != "" {
		return nil, unknownVariantError("resource set", r.Unknown)
	}
	type plain ResourceSet
	return json.Marshal(plain(r))
}

func (r *RetentionPolicy) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		return nil
	}
	*r = RetentionPolicy{}
	type plain RetentionPolicy
	return decodeOpenUnion(data, (*plain)(r), &r.Unknown, &r.emptyUnknown, "age", "infinite")
}

func (r RetentionPolicy) MarshalJSON() ([]byte, error) {
	if r.emptyUnknown || r.Unknown != "" {
		return nil, unknownVariantError("retention policy", r.Unknown)
	}
	type plain RetentionPolicy
	return json.Marshal(plain(r))
}

func (p *PublicNetPolicy) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		return nil
	}
	*p = PublicNetPolicy{}
	type plain PublicNetPolicy
	return decodeOpenUnion(data, (*plain)(p), &p.Unknown, &p.emptyUnknown, "cidrs")
}

func (p PublicNetPolicy) MarshalJSON() ([]byte, error) {
	if p.emptyUnknown || p.Unknown != "" {
		return nil, unknownVariantError("public net policy", p.Unknown)
	}
	type plain PublicNetPolicy
	return json.Marshal(plain(p))
}

func (p *PrivateNetPolicy) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		return nil
	}
	*p = PrivateNetPolicy{}
	type plain PrivateNetPolicy
	return decodeOpenUnion(data, (*plain)(p), &p.Unknown, &p.emptyUnknown, "aws")
}

func (p PrivateNetPolicy) MarshalJSON() ([]byte, error) {
	if p.emptyUnknown || p.Unknown != "" {
		return nil, unknownVariantError("private net policy", p.Unknown)
	}
	type plain PrivateNetPolicy
	return json.Marshal(plain(p))
}

func (p *PrivateNet) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		return nil
	}
	*p = PrivateNet{}
	type plain PrivateNet
	return decodeOpenUnion(data, (*plain)(p), &p.Unknown, nil, "aws")
}

func (m *Metric) UnmarshalJSON(data []byte) error {
	if isJSONNull(data) {
		return nil
	}
	*m = Metric{}
	type plain Metric
	return decodeOpenUnion(data, (*plain)(m), &m.Unknown, nil, "scalar", "accumulation", "gauge", "label", "record")
}

var jsonNull = []byte("null")

func isJSONNull(data []byte) bool {
	return bytes.Equal(bytes.TrimSpace(data), jsonNull)
}
