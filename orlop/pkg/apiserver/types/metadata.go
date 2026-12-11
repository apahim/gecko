package types

import (
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

// ValidateObjectName enforces the Kubernetes object name rule that a real
// apiserver applies generically through ValidateObjectMeta: metadata.name
// (and metadata.generateName) must be a lowercase RFC 1123 subdomain. Gecko
// must reject such names at admission so objects accepted here can never
// fail later when applied to a real Kubernetes cluster.
//
// An empty name is not an error: callers that support the generateName flow
// fill the name during storage, and the non-empty requirement is checked at
// the write handlers. A trailing '-' is allowed on generateName because
// storage appends a random suffix, mirroring upstream NameIsDNSSubdomain
// prefix handling.
func ValidateObjectName(obj metav1.Object) field.ErrorList {
	var allErrs field.ErrorList
	metadata := field.NewPath("metadata")

	if name := obj.GetName(); name != "" {
		for _, msg := range apivalidation.NameIsDNSSubdomain(name, false) {
			allErrs = append(allErrs, field.Invalid(metadata.Child("name"), name, msg))
		}
	}
	if generateName := obj.GetGenerateName(); generateName != "" {
		for _, msg := range apivalidation.NameIsDNSSubdomain(generateName, true) {
			allErrs = append(allErrs, field.Invalid(metadata.Child("generateName"), generateName, msg))
		}
	}
	return allErrs
}
