package slug

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/types"
)

func TestHashSlug(t *testing.T) {
	uid := types.UID("550e8400-e29b-41d4-a716-446655440000")

	slug := hashSlug(uid)
	require.Len(t, slug, slugHashLen)
	require.Regexp(t, regexp.MustCompile(`^[a-f0-9]{8}$`), slug)

	// Deterministic: same UID, same slug.
	require.Equal(t, slug, hashSlug(uid))

	// Distinct UIDs produce distinct slugs.
	require.NotEqual(t, slug, hashSlug(types.UID("650e8400-e29b-41d4-a716-446655440000")))

	// DNS-label safe: starts and ends with an alphanumeric character.
	require.Regexp(t, regexp.MustCompile(`^[a-z0-9].*[a-z0-9]$`), slug)
}

func TestNextSlug(t *testing.T) {
	base := "a1b2c3d4"

	tests := []struct {
		name  string
		slug  string
		want  string
		valid bool
	}{
		{name: "empty suffix starts at a", slug: base, want: base + "a", valid: true},
		{name: "increments", slug: base + "a", want: base + "b", valid: true},
		{name: "carries at z", slug: base + "z", want: base + "aa", valid: true},
		{name: "carries mid-suffix", slug: base + "az", want: base + "ba", valid: true},
		{name: "rolls the whole suffix", slug: base + "zz", want: base + "aaa", valid: true},
		{name: "cap at four discriminators", slug: base + "aaaa", want: "", valid: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := nextSlug(tt.slug)
			require.Equal(t, tt.valid, ok)
			if tt.valid {
				require.Equal(t, tt.want, got)
			}
		})
	}
}
