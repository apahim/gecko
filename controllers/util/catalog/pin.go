package catalog

import (
	"fmt"

	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"
)

// Fail-closed reasons for a pinned IAM template that is no longer usable for
// new work. The values are shared by the version-sync availability computation
// and the dispatch boundary's direct pinned-template observation, so the
// Version's Available condition and the boundary verdict always describe the
// same underlying template state with the same vocabulary.
const (
	// ReasonTemplateReferenceStale reports a pinned reference that no longer
	// identifies the retained catalog resource or its executable contract.
	ReasonTemplateReferenceStale = "TemplateReferenceStale"
	// ReasonTemplateReferenceInvalid reports a retained boundary whose
	// contract digest cannot be computed.
	ReasonTemplateReferenceInvalid = "TemplateReferenceInvalid"
	// ReasonTemplateUnverified reports the platform's revoked publication
	// assertion.
	ReasonTemplateUnverified = "TemplateUnverified"
	// ReasonTemplateReferenceReviewRequired reports a pinned reference whose
	// catalog entry is gone; the pin is immutable, so the outcome needs
	// review rather than silent repointing.
	ReasonTemplateReferenceReviewRequired = "TemplateReferenceReviewRequired"
)

// VerifyPinnedTemplate observes a live WIFConfigTemplate against an immutable
// pinned reference. An empty reason reports an intact, verified pin: the
// template still carries the pinned object identity and executable contract
// digest, and remains verified for new use. Any other outcome is a fail-closed
// state for new work, returned with its reason and a safe message. A nil
// template is the catalog-aging outcome: the pinned entry no longer exists.
// Verification revocation never invalidates a committed dispatch target; only
// the callers' receipt protocol decides redelivery.
func VerifyPinnedTemplate(template *privatev1.WIFConfigTemplate, pin privatev1.WIFConfigTemplateReference) (reason, message string) {
	if template == nil {
		return ReasonTemplateReferenceReviewRequired, fmt.Sprintf("The IAM catalog no longer contains the pinned template %q", pin.Name)
	}
	if string(template.UID) != pin.UID {
		return ReasonTemplateReferenceStale, fmt.Sprintf("Pinned template %q no longer identifies the retained catalog resource", pin.Name)
	}
	digest, err := privatev1.WIFConfigDigest(template.Spec)
	if err != nil {
		// Defensive: the digest protocol guards its own invariants and the
		// contract fields are plain strings, so this is not reachable for
		// stored contracts. Report it distinctly instead of claiming the pin
		// no longer matches a boundary that never digested.
		return ReasonTemplateReferenceInvalid, fmt.Sprintf("The contract digest of pinned template %q cannot be computed", pin.Name)
	}
	if digest != pin.Digest {
		return ReasonTemplateReferenceStale, fmt.Sprintf("Pinned template %q no longer matches the catalog contract digest", pin.Name)
	}
	if !privatev1.IsWIFConfigVerified(template.Spec) {
		return ReasonTemplateUnverified, fmt.Sprintf("Template %q is not verified for new use", pin.Name)
	}
	return "", ""
}
