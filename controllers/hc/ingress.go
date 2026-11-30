package hc

// This file holds the ingress-specific logic of the hc-controller: the
// sub-conditions derived from HyperShift feedback and Gecko's own staging
// state, and the public DefaultIngressReady aggregate over them. Everything here is
// gated on the cluster spec enabling the Ingress capability (see
// ingressSpecEnabled); clusters without an ingress service account never see
// any of these conditions.

import (
	"strings"
	"unicode"

	"github.com/openshift-online/gecko/controllers/client/transport"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ingressSpecEnabled reports whether the cluster spec enables the Ingress
// capability (an ingress service account email is set). The field is
// immutable, so the answer cannot change over the cluster's lifetime.
func ingressSpecEnabled(cluster *privatev1.Cluster) bool {
	gcp := cluster.Spec.Platform.GCP
	if gcp == nil {
		return false
	}
	ref := gcp.WorkloadIdentity.ServiceAccountsRef
	return ref != nil && ref.IngressEmail != nil
}

// applyIngressConditions writes the Gecko-owned ingress conditions: the
// HyperShift-observed credentials and default-certificate sync, the
// cert-manager certificate readiness, the locally-owned reference marker, and
// the public DefaultIngressReady aggregate over all of them.
func applyIngressConditions(cluster *privatev1.Cluster, mwStatus *transport.Status, enableIngress bool, ingressCredentials, ingressDefaultCert *metav1.Condition,
	ingressCertRequested, ingressCertApplied, hasHCFeedback bool, clusterNS string, gen int64) bool {
	changed := false
	if ingressCredentials != nil {
		changed = meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:               "DefaultIngressCredentialsReady",
			Status:             ingressCredentials.Status,
			Reason:             ingressCredentials.Reason,
			Message:            ingressCredentials.Message,
			ObservedGeneration: gen,
		}) || changed
	}
	if ingressDefaultCert != nil {
		changed = meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:               "DefaultIngressCertificateSynced",
			Status:             ingressDefaultCert.Status,
			Reason:             ingressDefaultCert.Reason,
			Message:            ingressDefaultCert.Message,
			ObservedGeneration: gen,
		}) || changed
	}
	if ingressCertRequested {
		ingressCertStatus, ingressCertReason, ingressCertMessage := certificateReadyCondition(mwStatus.ResourceStatuses,
			transport.ResourceKey("cert-manager.io", "v1", "certificates", clusterNS, "ingress-default-cert"))
		changed = meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:               "DefaultIngressCertificateIssued",
			Status:             metav1.ConditionStatus(ingressCertStatus),
			Reason:             ingressCertReason,
			Message:            ingressCertMessage,
			ObservedGeneration: gen,
		}) || changed
	}
	// The reference marker is owned by Gecko, not derived from HyperShift
	// feedback: HyperShift can only report IngressDefaultCertificateSynced
	// after the reference has been applied, so a feedback-derived marker could
	// not cover the window between the first apply and the first report.
	if ingressCertApplied {
		changed = meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:               "DefaultIngressCertificateApplied",
			Status:             metav1.ConditionTrue,
			Reason:             "ReferenceApplied",
			Message:            "HostedCluster references the default ingress certificate",
			ObservedGeneration: gen,
		}) || changed
	}
	// When fresh HostedCluster feedback omits an ingress observation that was
	// previously reported, mark the derived condition Unknown rather than
	// leaving the last value in place: conditions are consumed by automations
	// and must not go stale. A missing feedback document (empty read) is not
	// evidence the observation disappeared, so the reset only applies to fresh
	// feedback.
	if hasHCFeedback {
		if ingressCredentials == nil {
			changed = resetConditionToUnknown(cluster, "DefaultIngressCredentialsReady", "IngressCredentialsFound", gen) || changed
		}
		if ingressDefaultCert == nil {
			changed = resetConditionToUnknown(cluster, "DefaultIngressCertificateSynced", "IngressDefaultCertificateSynced", gen) || changed
		}
	}
	if enableIngress {
		// Computed last, from the sub-conditions as just written (or reset)
		// above, so the aggregate can never diverge from them.
		changed = applyDefaultIngressReadyCondition(cluster, gen) || changed
	}
	return changed
}

// ingressReadyInput is one sub-condition aggregated into DefaultIngressReady.
type ingressReadyInput struct {
	// condition is the observed sub-condition; nil when it has not been
	// reported, which counts as Unknown, never as a pass.
	condition *metav1.Condition
	// subject names the input in synthesized sentences when the sub-condition
	// carries no message of its own.
	subject string
}

// applyDefaultIngressReadyCondition writes the public DefaultIngressReady condition. It is
// only written for clusters that enable Ingress, and aggregates the sub-
// conditions rather than reporting any single one, so customers can answer
// "is ingress usable" without the private conditions.
func applyDefaultIngressReadyCondition(cluster *privatev1.Cluster, gen int64) bool {
	status, reason, message := ingressReadyAggregate(ingressReadyInputs(cluster))
	return meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               "DefaultIngressReady",
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: gen,
	})
}

// ingressReadyInputs collects the sub-conditions aggregated into DefaultIngressReady,
// in causal order: the ACME CNAME delegation, the wildcard certificate, the
// ingress credentials, and the default-certificate reference and sync.
// Downstream inputs are only collected once their upstream reports a result,
// so an early-stage cluster aggregates to Unknown instead of piling up
// not-yet-relevant failures.
func ingressReadyInputs(cluster *privatev1.Cluster) []ingressReadyInput {
	inputs := []ingressReadyInput{
		{observedHCCondition(cluster, "GCPACMECNAMEAvailable"), "the ACME DNS delegation CNAME"},
	}
	if defaultIngressCertificateRequested(cluster) {
		inputs = append(inputs, ingressReadyInput{
			condition: meta.FindStatusCondition(cluster.Status.Conditions, "DefaultIngressCertificateIssued"),
			subject:   "the default ingress certificate",
		})
	}
	inputs = append(inputs, ingressReadyInput{
		condition: meta.FindStatusCondition(cluster.Status.Conditions, "DefaultIngressCredentialsReady"),
		subject:   "the ingress service account credentials",
	})
	if defaultIngressCertificateIssued(cluster) || defaultIngressCertificateApplied(cluster) {
		inputs = append(inputs, ingressReadyInput{
			condition: meta.FindStatusCondition(cluster.Status.Conditions, "DefaultIngressCertificateApplied"),
			subject:   "the default ingress certificate reference",
		})
	}
	if synced := meta.FindStatusCondition(cluster.Status.Conditions, "DefaultIngressCertificateSynced"); synced != nil || defaultIngressCertificateApplied(cluster) {
		inputs = append(inputs, ingressReadyInput{
			condition: synced,
			subject:   "the default ingress certificate sync",
		})
	}
	return inputs
}

// ingressReadyAggregate folds the ingress sub-conditions into one status:
// False if any input is False, Unknown if any input is unreported or Unknown,
// and True only when every input is True. The message concatenates one
// sentence per non-True input, preferring each sub-condition's own message so
// the aggregate stays self-contained on the public API.
func ingressReadyAggregate(inputs []ingressReadyInput) (status metav1.ConditionStatus, reason, message string) {
	status = metav1.ConditionTrue
	var sentences []string
	for _, in := range inputs {
		switch {
		case in.condition == nil || in.condition.Status == metav1.ConditionUnknown:
			if status == metav1.ConditionTrue {
				status = metav1.ConditionUnknown
			}
			text := "the platform has not reported " + in.subject + " status"
			if in.condition != nil && in.condition.Message != "" {
				text = in.condition.Message
			}
			sentences = append(sentences, ingressSentence(text))
		case in.condition.Status == metav1.ConditionFalse:
			status = metav1.ConditionFalse
			text := in.condition.Message
			if text == "" {
				text = in.subject + " is not ready"
			}
			sentences = append(sentences, ingressSentence(text))
		}
	}
	switch status {
	case metav1.ConditionTrue:
		reason = "DefaultIngressReady"
	case metav1.ConditionFalse:
		reason = "DefaultIngressNotReady"
	default:
		reason = "DefaultIngressReadinessUnknown"
	}
	message = strings.Join(sentences, " ")
	return status, reason, message
}

// ingressSentence normalizes one aggregated sentence: trimmed, leading
// uppercase, trailing period.
func ingressSentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	r := []rune(text)
	r[0] = unicode.ToUpper(r[0])
	s := string(r)
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// resetConditionToUnknown marks an existing condition Unknown, reporting which
// HyperShift observation is no longer provided. Conditions that do not exist
// yet are left absent.
func resetConditionToUnknown(cluster *privatev1.Cluster, conditionType, observation string, gen int64) bool {
	if meta.FindStatusCondition(cluster.Status.Conditions, conditionType) == nil {
		return false
	}
	return meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               conditionType,
		Status:             metav1.ConditionUnknown,
		Reason:             "ObservationNotReported",
		Message:            "HyperShift is not reporting " + observation,
		ObservedGeneration: gen,
	})
}

// observedHCCondition returns a condition from the previous reconciliation's
// HostedCluster feedback.
func observedHCCondition(cluster *privatev1.Cluster, conditionType string) *metav1.Condition {
	if cluster.Status.HostedClusterResult == nil {
		return nil
	}
	return meta.FindStatusCondition(cluster.Status.HostedClusterResult.ObservedConditions, conditionType)
}

// defaultIngressCertificateRequested reports whether the ingress Certificate has been
// requested. HyperShift reports GCPACMECNAMEAvailable=True once the ACME
// delegation CNAME exists. Once the Certificate has reported status, keep
// managing it even if feedback is momentarily absent.
func defaultIngressCertificateRequested(cluster *privatev1.Cluster) bool {
	if c := observedHCCondition(cluster, "GCPACMECNAMEAvailable"); c != nil && c.Status == metav1.ConditionTrue {
		return true
	}
	return meta.FindStatusCondition(cluster.Status.Conditions, "DefaultIngressCertificateIssued") != nil
}

// defaultIngressCertificateIssued reports whether cert-manager produced the ingress
// serving secret.
func defaultIngressCertificateIssued(cluster *privatev1.Cluster) bool {
	c := meta.FindStatusCondition(cluster.Status.Conditions, "DefaultIngressCertificateIssued")
	return c != nil && c.Status == metav1.ConditionTrue
}

// defaultIngressCertificateApplied reports whether the HostedCluster already
// references the ingress Certificate. Once referenced, keep the reference so a
// transient feedback gap cannot remove it. The marker is set by Gecko when the
// reference is rendered, not derived from HyperShift feedback, so it also
// covers the window before HyperShift first reports the reference.
func defaultIngressCertificateApplied(cluster *privatev1.Cluster) bool {
	c := meta.FindStatusCondition(cluster.Status.Conditions, "DefaultIngressCertificateApplied")
	return c != nil && c.Status == metav1.ConditionTrue
}
