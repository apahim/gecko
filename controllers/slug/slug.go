// Package slug implements the DNS slug allocation controller. Each Cluster
// gets a slug that makes its DNS names (<safeName>-<slug>.<baseDomain>)
// unique across all clusters, fixing the collisions described in GCP-1572:
// the literal "user" slug, namespaced-name collisions, and the 17-character
// safeName truncation.
package slug

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"k8s.io/apimachinery/pkg/types"
)

const (
	// slugHashLen is the number of hex characters taken from the SHA-256 of
	// the cluster UID to form the base slug.
	slugHashLen = 8

	// maxSlugDiscriminators bounds the collision-discriminator suffix
	// appended after the hash (e.g. "a", "b", ... "aa"), keeping allocated
	// slugs within the spec.slug schema (8 hex + at most 4 [a-z] chars).
	maxSlugDiscriminators = 4

	// ConditionSlugComputed reports that the Cluster's DNS slug has been
	// allocated and persisted in spec.slug.
	ConditionSlugComputed = "SlugComputed"

	// ReasonSlugAllocated is set when a new slug was derived from the UID.
	ReasonSlugAllocated = "SlugAllocated"

	// ReasonSlugBackfilled is set when an existing cluster (DNS already
	// published with the "user" slug) was backfilled with "user" verbatim.
	ReasonSlugBackfilled = "SlugBackfilled"

	// ReasonSlugAllocationFailed is set when allocation could not find a
	// free slug within the discriminator cap.
	ReasonSlugAllocationFailed = "SlugAllocationFailed"
)

// hashSlug returns the first slugHashLen hex characters of the SHA-256 of
// the cluster UID. UIDs are unique and never reused, so the hash is a
// deterministic, collision-resistant base for the slug.
func hashSlug(uid types.UID) string {
	sum := sha256.Sum256([]byte(uid))
	return hex.EncodeToString(sum[:])[:slugHashLen]
}

// nextSlug advances the collision-discriminator suffix of a slug by one,
// counting base-26 over [a-z]: "a1b2c3d4" -> "a1b2c3d4a" -> "a1b2c3d4b" ...
// "a1b2c3d4z" -> "a1b2c3d4aa". It returns false when advancing would exceed
// maxSlugDiscriminators suffix characters.
func nextSlug(slug string) (string, bool) {
	suffix := slug[slugHashLen:]
	if len(suffix) >= maxSlugDiscriminators {
		return "", false
	}
	// Increment the base-26 suffix with carry; an empty suffix starts at "a".
	digits := []byte(suffix)
	i := len(digits) - 1
	for {
		if i < 0 {
			digits = append([]byte{'a' - 1}, digits...)
			i = 0
		}
		if digits[i] < 'z' {
			digits[i]++
			break
		}
		digits[i] = 'a'
		i--
	}
	return slug[:slugHashLen] + string(digits), true
}

// slugAllocationError reports that no free slug could be allocated within
// the discriminator cap. In practice this cannot happen: it requires more
// than 26^4 clusters colliding on the same 32-bit hash prefix.
type slugAllocationError struct {
	base string
}

func (e *slugAllocationError) Error() string {
	return fmt.Sprintf("no free DNS slug found for base %q within %d discriminator characters", e.base, maxSlugDiscriminators)
}
