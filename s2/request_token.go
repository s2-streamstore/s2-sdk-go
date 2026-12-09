package s2

import "github.com/google/uuid"

func newRequestToken() string {
	return uuid.NewString()
}
