package hc_test

// Ingress-specific reconcile tests for the hc-controller.

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/openshift-online/gecko/controllers/client/transport"
	"github.com/openshift-online/gecko/controllers/client/transport/mock"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func clusterWithIngressEmail(clusterID, email string) *privatev1.Cluster {
	cluster := buildReadyCluster(clusterID, "4.15.0")
	cluster.Spec.Platform.GCP.WorkloadIdentity.ServiceAccountsRef = &privatev1.ServiceAccountsRef{
		IngressEmail: &email,
	}
	return cluster
}

func TestReconcile_IngressCertificateStaged(t *testing.T) {
	clusterID := "cluster-ingress"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := clusterWithIngressEmail(clusterID, "ingress@my-project.iam.gserviceaccount.com")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
		ObservedConditions: []metav1.Condition{{
			Type: "GCPACMECNAMEAvailable", Status: metav1.ConditionTrue, Reason: "GCPSuccess",
		}},
	}

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
		ResourceStatuses: map[string]map[string]string{
			hostedClusterResourceKey(cluster): {"availableCondition": "True"},
		},
	}

	r, _ := buildReconciler(t, cluster, nil, tr, nil)
	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)
	require.Len(t, tr.ApplyCalls[0].Manifests, 6, "the ingress Certificate is added once the ACME CNAME exists")

	hc := findManifest(t, tr.ApplyCalls[0].Manifests, "HostedCluster", cluster.Spec.SafeName)
	require.NotContains(t, hc["spec"].(map[string]any), "operatorConfiguration")
	findManifest(t, tr.ApplyCalls[0].Manifests, "Certificate", "ingress-default-cert")
}

func TestReconcile_DefaultIngressCertificateStagedAfterReady(t *testing.T) {
	clusterID := "cluster-ingress"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := clusterWithIngressEmail(clusterID, "ingress@my-project.iam.gserviceaccount.com")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
		ObservedConditions: []metav1.Condition{{
			Type: "GCPACMECNAMEAvailable", Status: metav1.ConditionTrue, Reason: "GCPSuccess",
		}},
	}
	cluster.Status.Conditions = []metav1.Condition{{
		Type: "DefaultIngressCertificateIssued", Status: metav1.ConditionTrue, Reason: "CertificateReady",
	}}

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
		ResourceStatuses: map[string]map[string]string{
			hostedClusterResourceKey(cluster): {"availableCondition": "True"},
		},
	}

	r, _ := buildReconciler(t, cluster, nil, tr, nil)
	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)

	hc := findManifest(t, tr.ApplyCalls[0].Manifests, "HostedCluster", cluster.Spec.SafeName)
	operatorConfig, ok := hc["spec"].(map[string]any)["operatorConfiguration"].(map[string]any)
	require.True(t, ok, "the HostedCluster must reference the ready ingress certificate")
	ingressOperator := operatorConfig["ingressOperator"].(map[string]any)
	require.Equal(t, "ingress-default-cert",
		ingressOperator["defaultCertificate"].(map[string]any)["name"])
}

// TestReconcile_DefaultIngressCertificateSurvivesEmptyCertRead verifies that
// the defaultCertificate reference, once rendered, is not withdrawn when the
// Certificate status read comes back present-but-empty before HyperShift has
// first reported IngressDefaultCertificateSynced. The applied marker is owned
// by Gecko, not derived from HyperShift feedback.
func TestReconcile_DefaultIngressCertificateSurvivesEmptyCertRead(t *testing.T) {
	clusterID := "cluster-ingress-empty-read"
	mcName := "mc-cluster-1"
	groupKey := mustClusterGroupKey("hyperfleet", clusterID)

	cluster := clusterWithIngressEmail(clusterID, "ingress-op@my-project.iam.gserviceaccount.com")
	cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
		ObservedConditions: []metav1.Condition{{
			Type: "GCPACMECNAMEAvailable", Status: metav1.ConditionTrue, Reason: "GCPSuccess",
		}},
	}
	// The certificate was Ready at the end of the previous reconcile...
	cluster.Status.Conditions = []metav1.Condition{{
		Type: "DefaultIngressCertificateIssued", Status: metav1.ConditionTrue, Reason: "CertificateReady",
	}}

	tr := mock.New()
	tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
		Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
		ResourceStatuses: map[string]map[string]string{
			hostedClusterResourceKey(cluster): {"availableCondition": "True"},
			// ...but this reconcile reads it back present-but-empty
			// (KubeContent has not synced).
			"cert-manager.io/v1/certificates/clusters-" + clusterID + "/ingress-default-cert": {},
		},
	}

	r, storeClient := buildReconciler(t, cluster, nil, tr, nil)

	// Reconcile 1: renders the reference and records the local marker even
	// though the fresh certificate read is empty and HyperShift has not yet
	// reported IngressDefaultCertificateSynced.
	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 1)
	hc := findManifest(t, tr.ApplyCalls[0].Manifests, "HostedCluster", cluster.Spec.SafeName)
	require.Contains(t, hc["spec"].(map[string]any), "operatorConfiguration",
		"the ready certificate must be referenced")

	captured := storeClient.statusWriter.captured.(*privatev1.Cluster)
	require.Equal(t, metav1.ConditionFalse,
		meta.FindStatusCondition(captured.Status.Conditions, "DefaultIngressCertificateIssued").Status,
		"the empty certificate read must be reflected")
	applied := meta.FindStatusCondition(captured.Status.Conditions, "DefaultIngressCertificateApplied")
	require.NotNil(t, applied, "rendering the reference must set the Gecko-owned marker")
	require.Equal(t, metav1.ConditionTrue, applied.Status)
	require.Nil(t, meta.FindStatusCondition(captured.Status.Conditions, "DefaultIngressCertificateSynced"),
		"HyperShift has not reported the sync yet")

	// Reconcile 2: same empty read, still no HyperShift report — the reference
	// must survive.
	storeClient.cluster = captured.DeepCopy()
	_, err = r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)
	require.Len(t, tr.ApplyCalls, 2)
	hc = findManifest(t, tr.ApplyCalls[1].Manifests, "HostedCluster", cluster.Spec.SafeName)
	require.Contains(t, hc["spec"].(map[string]any), "operatorConfiguration",
		"the reference must survive a transient empty certificate read before the first HyperShift report")
}

// TestReconcile_IngressConditionsResetWhenObservationMissing verifies that
// ingress conditions derived from HyperShift observations are marked Unknown
// when fresh feedback no longer contains the observation, and that a
// present-but-empty feedback read (no fresh data) leaves them untouched.
func TestReconcile_IngressConditionsResetWhenObservationMissing(t *testing.T) {
	for _, tc := range []struct {
		name       string
		hcFeedback map[string]string
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name:       "fresh feedback without the observation resets to Unknown",
			hcFeedback: map[string]string{"availableCondition": "True"},
			wantStatus: metav1.ConditionUnknown,
			wantReason: "ObservationNotReported",
		},
		{
			name:       "empty feedback read preserves the last value",
			hcFeedback: map[string]string{},
			wantStatus: metav1.ConditionTrue,
			wantReason: "AsExpected",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusterID := "cluster-ingress-reset"
			mcName := "mc-cluster-1"
			groupKey := mustClusterGroupKey("hyperfleet", clusterID)

			cluster := clusterWithIngressEmail(clusterID, "ingress-reset@my-project.iam.gserviceaccount.com")
			// HyperShift previously reported both observations.
			cluster.Status.HostedClusterResult = &privatev1.HostedClusterResult{
				ObservedConditions: []metav1.Condition{
					{Type: "IngressCredentialsFound", Status: metav1.ConditionTrue, Reason: "AsExpected"},
					{Type: "IngressDefaultCertificateSynced", Status: metav1.ConditionTrue, Reason: "AsExpected"},
				},
			}
			cluster.Status.Conditions = []metav1.Condition{
				{Type: "DefaultIngressCredentialsReady", Status: metav1.ConditionTrue, Reason: "AsExpected"},
				{Type: "DefaultIngressCertificateSynced", Status: metav1.ConditionTrue, Reason: "AsExpected"},
			}

			tr := mock.New()
			tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
				Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
				ResourceStatuses: map[string]map[string]string{
					hostedClusterResourceKey(cluster): tc.hcFeedback,
				},
			}

			r, storeClient := buildReconciler(t, cluster, nil, tr, nil)
			_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
			require.NoError(t, err)
			require.True(t, storeClient.statusWriter.called)

			updated := storeClient.statusWriter.captured.(*privatev1.Cluster)
			for _, conditionType := range []string{"DefaultIngressCredentialsReady", "DefaultIngressCertificateSynced"} {
				condition := meta.FindStatusCondition(updated.Status.Conditions, conditionType)
				require.NotNil(t, condition)
				require.Equal(t, tc.wantStatus, condition.Status, conditionType)
				require.Equal(t, tc.wantReason, condition.Reason, conditionType)
			}
		})
	}
}

func TestReconcile_IngressConditionsGateAvailability(t *testing.T) {
	for _, tc := range []struct {
		name          string
		conditionType string
		conditionName string
		reason        string
	}{
		{
			name:          "ingress credentials missing",
			conditionType: "IngressCredentialsFound",
			conditionName: "DefaultIngressCredentialsReady",
			reason:        "IngressServiceAccountNotFound",
		},
		{
			name:          "default certificate missing",
			conditionType: "IngressDefaultCertificateSynced",
			conditionName: "DefaultIngressCertificateSynced",
			reason:        "SecretNotFound",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clusterID := "cluster-ingress"
			mcName := "mc-cluster-1"
			groupKey := mustClusterGroupKey("hyperfleet", clusterID)

			cluster := clusterWithIngressEmail(clusterID, "ingress@my-project.iam.gserviceaccount.com")
			conditions, err := json.Marshal([]metav1.Condition{{
				Type: tc.conditionType, Status: metav1.ConditionFalse,
				Reason: tc.reason, Message: "ingress is not ready",
			}})
			require.NoError(t, err)

			tr := mock.New()
			tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
				Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
				ResourceStatuses: map[string]map[string]string{
					hostedClusterResourceKey(cluster): {
						"availableCondition": "True",
						"versionConditions":  string(conditions),
					},
				},
			}

			r, store := buildReconciler(t, cluster, nil, tr, nil)
			_, err = r.Reconcile(context.Background(), clusterReq(clusterID))
			require.NoError(t, err)
			require.True(t, store.statusWriter.called)

			updated := store.statusWriter.captured.(*privatev1.Cluster)
			available := meta.FindStatusCondition(updated.Status.Conditions, "HostedClusterAvailable")
			require.NotNil(t, available)
			require.Equal(t, metav1.ConditionFalse, available.Status)
			require.Equal(t, tc.reason, available.Reason)

			condition := meta.FindStatusCondition(updated.Status.Conditions, tc.conditionName)
			require.NotNil(t, condition)
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.Equal(t, tc.reason, condition.Reason)
		})
	}
}

// TestReconcile_DefaultIngressReadyAggregate verifies the DefaultIngressReady aggregate:
// True only when every input of the ingress chain reports True, False with
// each failing input's message concatenated as sentences, Unknown when
// observations are missing from fresh feedback.
func TestReconcile_DefaultIngressReadyAggregate(t *testing.T) {
	const certKey = "cert-manager.io/v1/certificates/clusters-%s/ingress-default-cert"

	t.Run("ready when the whole chain reports True", func(t *testing.T) {
		clusterID := "cluster-ingress"
		mcName := "mc-cluster-1"
		groupKey := mustClusterGroupKey("hyperfleet", clusterID)

		cluster := clusterWithIngressEmail(clusterID, "ingress@my-project.iam.gserviceaccount.com")
		cluster.Status.Conditions = []metav1.Condition{
			{Type: "DefaultIngressCertificateIssued", Status: metav1.ConditionTrue, Reason: "CertificateReady"},
			{Type: "DefaultIngressCertificateApplied", Status: metav1.ConditionTrue, Reason: "ReferenceApplied"},
		}
		conditions, err := json.Marshal([]metav1.Condition{
			{Type: "GCPACMECNAMEAvailable", Status: metav1.ConditionTrue, Reason: "GCPSuccess"},
			{Type: "IngressCredentialsFound", Status: metav1.ConditionTrue, Reason: "AsExpected"},
			{Type: "IngressDefaultCertificateSynced", Status: metav1.ConditionTrue, Reason: "AsExpected"},
		})
		require.NoError(t, err)

		tr := mock.New()
		tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
			Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
			ResourceStatuses: map[string]map[string]string{
				hostedClusterResourceKey(cluster): {"availableCondition": "True", "versionConditions": string(conditions)},
				fmt.Sprintf(certKey, cluster.UID): {"readyCondition": "True"},
			},
		}

		r, store := buildReconciler(t, cluster, nil, tr, nil)
		_, err = r.Reconcile(context.Background(), clusterReq(clusterID))
		require.NoError(t, err)
		require.True(t, store.statusWriter.called)

		ingressReady := meta.FindStatusCondition(store.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, "DefaultIngressReady")
		require.NotNil(t, ingressReady)
		require.Equal(t, metav1.ConditionTrue, ingressReady.Status)
		require.Equal(t, "DefaultIngressReady", ingressReady.Reason)
		require.Empty(t, ingressReady.Message)
	})

	t.Run("False concatenates every failing input's message", func(t *testing.T) {
		clusterID := "cluster-ingress"
		mcName := "mc-cluster-1"
		groupKey := mustClusterGroupKey("hyperfleet", clusterID)

		cluster := clusterWithIngressEmail(clusterID, "ingress@my-project.iam.gserviceaccount.com")
		cluster.Status.Conditions = []metav1.Condition{
			{Type: "DefaultIngressCertificateIssued", Status: metav1.ConditionTrue, Reason: "CertificateReady"},
			{Type: "DefaultIngressCertificateApplied", Status: metav1.ConditionTrue, Reason: "ReferenceApplied"},
		}
		conditions, err := json.Marshal([]metav1.Condition{
			{Type: "GCPACMECNAMEAvailable", Status: metav1.ConditionTrue, Reason: "GCPSuccess"},
			{Type: "IngressCredentialsFound", Status: metav1.ConditionFalse,
				Reason: "IngressServiceAccountNotFound", Message: "the ingress service account was not found"},
			{Type: "IngressDefaultCertificateSynced", Status: metav1.ConditionFalse,
				Reason: "SecretNotFound", Message: "secret not found"},
		})
		require.NoError(t, err)

		tr := mock.New()
		tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
			Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
			ResourceStatuses: map[string]map[string]string{
				hostedClusterResourceKey(cluster): {"availableCondition": "True", "versionConditions": string(conditions)},
				fmt.Sprintf(certKey, cluster.UID): {"readyCondition": "True"},
			},
		}

		r, store := buildReconciler(t, cluster, nil, tr, nil)
		_, err = r.Reconcile(context.Background(), clusterReq(clusterID))
		require.NoError(t, err)
		require.True(t, store.statusWriter.called)

		ingressReady := meta.FindStatusCondition(store.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, "DefaultIngressReady")
		require.NotNil(t, ingressReady)
		require.Equal(t, metav1.ConditionFalse, ingressReady.Status)
		require.Equal(t, "DefaultIngressNotReady", ingressReady.Reason)
		require.Equal(t, "The ingress service account was not found. Secret not found.", ingressReady.Message)
	})

	t.Run("Unknown when fresh feedback omits the observations", func(t *testing.T) {
		clusterID := "cluster-ingress"
		mcName := "mc-cluster-1"
		groupKey := mustClusterGroupKey("hyperfleet", clusterID)

		cluster := clusterWithIngressEmail(clusterID, "ingress@my-project.iam.gserviceaccount.com")
		// The feedback-derived sub-conditions exist from previous feedback, so
		// their omission from fresh feedback resets them to Unknown (with their
		// own message) rather than leaving them absent.
		cluster.Status.Conditions = []metav1.Condition{
			{Type: "DefaultIngressCertificateIssued", Status: metav1.ConditionTrue, Reason: "CertificateReady"},
			{Type: "DefaultIngressCredentialsReady", Status: metav1.ConditionTrue, Reason: "AsExpected"},
			{Type: "DefaultIngressCertificateSynced", Status: metav1.ConditionTrue, Reason: "AsExpected"},
			{Type: "DefaultIngressCertificateApplied", Status: metav1.ConditionTrue, Reason: "ReferenceApplied"},
		}
		conditions, err := json.Marshal([]metav1.Condition{
			{Type: "GCPACMECNAMEAvailable", Status: metav1.ConditionTrue, Reason: "GCPSuccess"},
		})
		require.NoError(t, err)

		tr := mock.New()
		tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
			Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
			ResourceStatuses: map[string]map[string]string{
				hostedClusterResourceKey(cluster): {"availableCondition": "True", "versionConditions": string(conditions)},
				fmt.Sprintf(certKey, cluster.UID): {"readyCondition": "True"},
			},
		}

		r, store := buildReconciler(t, cluster, nil, tr, nil)
		_, err = r.Reconcile(context.Background(), clusterReq(clusterID))
		require.NoError(t, err)
		require.True(t, store.statusWriter.called)

		ingressReady := meta.FindStatusCondition(store.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, "DefaultIngressReady")
		require.NotNil(t, ingressReady)
		require.Equal(t, metav1.ConditionUnknown, ingressReady.Status)
		require.Equal(t, "DefaultIngressReadinessUnknown", ingressReady.Reason)
		// The credentials and sync sub-conditions were reset to Unknown with
		// their own message this reconcile; the aggregate must carry that text
		// through instead of the synthesized fallback.
		require.Equal(t, "HyperShift is not reporting IngressCredentialsFound. "+
			"HyperShift is not reporting IngressDefaultCertificateSynced.", ingressReady.Message)
	})

	t.Run("absent without an ingress service account", func(t *testing.T) {
		clusterID := "cluster-no-ingress"
		mcName := "mc-cluster-1"
		groupKey := mustClusterGroupKey("hyperfleet", clusterID)

		cluster := buildReadyCluster(clusterID, "4.15.0")

		tr := mock.New()
		tr.StatusOverrides[mcName+"/"+groupKey] = &transport.Status{
			Conditions: []metav1.Condition{{Type: "Applied", Status: metav1.ConditionTrue, Reason: "AppliedSuccessfully"}},
			ResourceStatuses: map[string]map[string]string{
				hostedClusterResourceKey(cluster): {"availableCondition": "True"},
			},
		}

		r, store := buildReconciler(t, cluster, nil, tr, nil)
		_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
		require.NoError(t, err)

		require.Nil(t, meta.FindStatusCondition(store.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, "DefaultIngressReady"),
			"DefaultIngressReady must not be written for clusters that do not enable Ingress")
	})
}

// TestReconcile_DefaultIngressReadyWithoutFeedback verifies the cold-start path:
// with ingress enabled but no status feedback at all, DefaultIngressReady is
// Unknown and its message names the unreported inputs.
func TestReconcile_DefaultIngressReadyWithoutFeedback(t *testing.T) {
	clusterID := "cluster-ingress-no-status"

	cluster := clusterWithIngressEmail(clusterID, "ingress@my-project.iam.gserviceaccount.com")

	tr := mock.New()

	r, store := buildReconciler(t, cluster, nil, tr, nil)
	_, err := r.Reconcile(context.Background(), clusterReq(clusterID))
	require.NoError(t, err)

	ingressReady := meta.FindStatusCondition(store.statusWriter.captured.(*privatev1.Cluster).Status.Conditions, "DefaultIngressReady")
	require.NotNil(t, ingressReady)
	require.Equal(t, metav1.ConditionUnknown, ingressReady.Status)
	require.Equal(t, "DefaultIngressReadinessUnknown", ingressReady.Reason)
	require.Equal(t, "The platform has not reported the ACME DNS delegation CNAME status. "+
		"The platform has not reported the ingress service account credentials status.", ingressReady.Message)
}
