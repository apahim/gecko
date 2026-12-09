// Package firestore implements transport.Client using Google Cloud Firestore
// as the transport layer via kube-applier-gcp desire documents.
package firestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/option"

	"github.com/openshift-online/gecko/controllers/client/transport"
	"github.com/openshift-online/gecko/controllers/util/logger"
	"github.com/openshift-online/kube-applier-gcp/pkg/api/kubeapplier"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
)

const (
	collectionApplyDesires  = "applydesires"
	collectionReadDesires   = "readdesires"
	collectionDeleteDesires = "deletedesires"
)

const (
	specsDBName  = "specs"
	statusDBName = "status"

	// maxDeleteBatchSize is the maximum number of resources to delete per
	// Firestore transaction. Each resource requires 3 writes (Set DeleteDesire,
	// Delete ReadDesire, Delete ApplyDesire) and Firestore limits transactions
	// to 500 writes.
	maxDeleteBatchSize = 166

	// maxReportedFailures caps the failure details returned in DeleteStatus;
	// FailedCount always carries the full count.
	maxReportedFailures = 5

	// maxReportedPendingResources caps the pending resource references
	// returned in DeleteStatus; PendingCount always carries the full count.
	maxReportedPendingResources = 10
)

// mcClients caches the Firestore client pair for one management cluster.
type mcClients struct {
	specs  *firestore.Client // specs DB (apply/read/delete desires written here)
	status *firestore.Client // status DB (status read back from here)
}

// Client implements transport.Client using Firestore as the transport.
// One pair of *firestore.Client is maintained per management cluster.
// MCs are identified by their GCP project ID.
type Client struct {
	mu    sync.RWMutex
	cache map[string]*mcClients
	log   logger.Logger
	// dialOpts are extra grpc/firestore client options, used to inject emulator settings in tests.
	dialOpts []option.ClientOption
	// rec records desire write metrics; nil (the default) disables recording.
	rec *recorder
}

// Ensure Client implements transport.Client.
var _ transport.Client = (*Client)(nil)

// New creates a new Firestore transport client.
// The management cluster name passed to Apply/GetStatus/Delete is used directly
// as the GCP project ID.
// Use opts to inject emulator settings in tests (e.g. option.WithEndpoint).
func New(log logger.Logger, opts ...option.ClientOption) *Client {
	return &Client{
		cache:    make(map[string]*mcClients),
		log:      log,
		dialOpts: opts,
	}
}

// WithMetrics attaches desire-write metrics bound to a controller label
// (ControllerHC or ControllerNodePool) and returns the client for chaining. Call
// it once at startup, before any reconciler receives the client.
func (c *Client) WithMetrics(m *Metrics, controller string) *Client {
	c.rec = m.forController(controller)
	return c
}

// clients returns (or lazily creates) the Firestore client pair for the given MC.
func (c *Client) clients(ctx context.Context, mcName string) (*mcClients, error) {
	c.mu.RLock()
	if mc, ok := c.cache[mcName]; ok {
		c.mu.RUnlock()
		return mc, nil
	}
	c.mu.RUnlock()

	// Construct clients outside the lock to avoid blocking other goroutines
	// during gRPC dialing. MCs are identified by their GCP project ID.
	specsClient, err := firestore.NewClientWithDatabase(ctx, mcName, specsDBName, c.dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("firestore transport: create specs client for MC %q: %w", mcName, err)
	}

	statusClient, err := firestore.NewClientWithDatabase(ctx, mcName, statusDBName, c.dialOpts...)
	if err != nil {
		specsClient.Close()
		return nil, fmt.Errorf("firestore transport: create status client for MC %q: %w", mcName, err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	// Re-check after acquiring write lock — another goroutine may have populated
	// the cache while we were dialing. Close the duplicate pair if so.
	if mc, ok := c.cache[mcName]; ok {
		specsClient.Close()
		statusClient.Close()
		return mc, nil
	}

	mc := &mcClients{specs: specsClient, status: statusClient}
	c.cache[mcName] = mc
	return mc, nil
}

// Apply decomposes the manifests into individual resources and writes one
// ApplyDesire + one ReadDesire document per resource to the specs DB.
// Returns the current status by calling GetStatus after writing.
func (c *Client) Apply(ctx context.Context, targetCluster, groupKey string, manifests [][]byte) (*transport.Status, error) {
	mc, err := c.clients(ctx, targetCluster)
	if err != nil {
		return nil, err
	}

	// Validate and build every document before any write is enqueued, so an
	// input error cannot publish a partial batch.
	type applyDocs struct {
		applyID, readID     string
		applyData, readData map[string]any
	}
	docs := make([]applyDocs, 0, len(manifests))
	for _, raw := range manifests {
		if len(raw) == 0 {
			continue
		}

		ref, unknownKind, err := parseManifest(raw)
		if err != nil {
			return nil, fmt.Errorf("firestore transport: Apply %s/%s: %w", targetCluster, groupKey, err)
		}
		if unknownKind {
			c.log.Infof(ctx, "firestore transport: Apply %s/%s: unknown Kind for resource %s/%s — using fallback pluralization, add it to kindToResource if incorrect", targetCluster, groupKey, ref.Namespace, ref.Name)
		}

		applyID, applyData, err := buildApplyDesireDoc(groupKey, targetCluster, ref, raw)
		if err != nil {
			return nil, fmt.Errorf("firestore transport: Apply %s/%s build apply desire: %w", targetCluster, groupKey, err)
		}
		readID, readData := buildReadDesireDoc(groupKey, targetCluster, ref)
		docs = append(docs, applyDocs{applyID: applyID, applyData: applyData, readID: readID, readData: readData})
	}

	start := time.Now()
	batch := mc.specs.BulkWriter(ctx)

	var writes []pendingWrite
	// preErr is a failure enqueueing a write (the bulk writer rejected the
	// document). Documents already enqueued are still flushed and counted by
	// settle below.
	var preErr error

	for _, d := range docs {
		job, err := batch.Set(mc.specs.Collection(collectionApplyDesires).Doc(d.applyID), d.applyData)
		if err != nil {
			preErr = fmt.Errorf("firestore transport: Apply %s/%s set apply desire: %w", targetCluster, groupKey, err)
			break
		}
		writes = append(writes, pendingWrite{kind: kindApply, wait: jobWait(job)})

		job, err = batch.Set(mc.specs.Collection(collectionReadDesires).Doc(d.readID), d.readData)
		if err != nil {
			preErr = fmt.Errorf("firestore transport: Apply %s/%s set read desire: %w", targetCluster, groupKey, err)
			break
		}
		writes = append(writes, pendingWrite{kind: kindRead, wait: jobWait(job)})
	}

	writeErr := settle(c.rec, batch.Flush, writes, start)
	if preErr != nil {
		if writeErr != nil {
			c.log.Errorf(ctx, "firestore transport: Apply %s/%s write error while aborting on an earlier failure: %v", targetCluster, groupKey, writeErr)
		}
		return nil, preErr
	}
	if writeErr != nil {
		return nil, fmt.Errorf("firestore transport: Apply %s/%s write error: %w", targetCluster, groupKey, writeErr)
	}

	c.log.Infof(ctx, "firestore transport: applied %d manifests for %s/%s", len(manifests), targetCluster, groupKey)

	return c.GetStatus(ctx, targetCluster, groupKey)
}

// Observe writes one ReadDesire document per ref to the specs DB without a
// matching ApplyDesire, so the object's status is returned by GetStatus while
// the object stays owned by another component.
func (c *Client) Observe(ctx context.Context, targetCluster, groupKey string, refs []transport.ResourceRef) error {
	if len(refs) == 0 {
		return nil
	}
	mc, err := c.clients(ctx, targetCluster)
	if err != nil {
		return err
	}

	start := time.Now()
	batch := mc.specs.BulkWriter(ctx)
	writes := make([]pendingWrite, 0, len(refs))
	var preErr error
	for _, r := range refs {
		ref := kubeapplier.ResourceReference{
			Group: r.Group, Version: r.Version, Resource: r.Resource, Namespace: r.Namespace, Name: r.Name,
		}
		readID, readData := buildReadDesireDoc(groupKey, targetCluster, ref)
		job, err := batch.Set(mc.specs.Collection(collectionReadDesires).Doc(readID), readData)
		if err != nil {
			preErr = fmt.Errorf("firestore transport: Observe %s/%s set read desire: %w", targetCluster, groupKey, err)
			break
		}
		writes = append(writes, pendingWrite{kind: kindRead, wait: jobWait(job)})
	}

	writeErr := settle(c.rec, batch.Flush, writes, start)
	if preErr != nil {
		if writeErr != nil {
			c.log.Errorf(ctx, "firestore transport: Observe %s/%s write error while aborting on an earlier failure: %v", targetCluster, groupKey, writeErr)
		}
		return preErr
	}
	if writeErr != nil {
		return fmt.Errorf("firestore transport: Observe %s/%s write error: %w", targetCluster, groupKey, writeErr)
	}
	return nil
}

// GetStatus compares expected Desire documents with the ApplyDesire and
// ReadDesire statuses currently available for the given groupKey. Read targets
// registered by Observe do not contribute to Stale.
func (c *Client) GetStatus(ctx context.Context, targetCluster, groupKey string) (*transport.Status, error) {
	mc, err := c.clients(ctx, targetCluster)
	if err != nil {
		return nil, err
	}

	specsApplySnaps, err := mc.specs.Collection(collectionApplyDesires).
		Where("spec.groupKey", "==", groupKey).
		Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("firestore transport: GetStatus %s/%s query specs apply desires: %w", targetCluster, groupKey, err)
	}

	statusApplySnaps, err := mc.status.Collection(collectionApplyDesires).
		Where("spec.groupKey", "==", groupKey).
		Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("firestore transport: GetStatus %s/%s query status apply desires: %w", targetCluster, groupKey, err)
	}

	specsReadSnaps, err := mc.specs.Collection(collectionReadDesires).
		Where("spec.groupKey", "==", groupKey).
		Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("firestore transport: GetStatus %s/%s query specs read desires: %w", targetCluster, groupKey, err)
	}

	statusReadSnaps, err := mc.status.Collection(collectionReadDesires).
		Where("spec.groupKey", "==", groupKey).
		Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("firestore transport: GetStatus %s/%s query status read desires: %w", targetCluster, groupKey, err)
	}

	stale := false
	appliedIDs := make(map[string]bool, len(specsApplySnaps))
	for _, snap := range specsApplySnaps {
		appliedIDs[snap.Ref.ID] = true
	}
	statusApplyByID := make(map[string]*firestore.DocumentSnapshot, len(statusApplySnaps))
	for _, snap := range statusApplySnaps {
		statusApplyByID[snap.Ref.ID] = snap
	}
	applyDesires := make([]kubeapplier.ApplyDesire, 0, len(specsApplySnaps))
	for _, specsSnap := range specsApplySnaps {
		var specsAD kubeapplier.ApplyDesire
		if err := specsSnap.DataTo(&specsAD); err != nil {
			return nil, fmt.Errorf("firestore transport: GetStatus %s/%s decode specs apply desire %s: %w", targetCluster, groupKey, specsSnap.Ref.ID, err)
		}
		snap, ok := statusApplyByID[specsSnap.Ref.ID]
		if !ok {
			applyDesires = append(applyDesires, kubeapplier.ApplyDesire{Spec: specsAD.Spec})
			stale = true
			continue
		}
		var ad kubeapplier.ApplyDesire
		if err := snap.DataTo(&ad); err != nil {
			return nil, fmt.Errorf("firestore transport: GetStatus %s/%s decode apply desire %s: %w", targetCluster, groupKey, snap.Ref.ID, err)
		}
		if ad.Status.ObservedDesireUpdateTime.Before(specsSnap.UpdateTime) {
			stale = true
		}
		applyDesires = append(applyDesires, ad)
	}

	statusReadByID := make(map[string]*firestore.DocumentSnapshot, len(statusReadSnaps))
	for _, snap := range statusReadSnaps {
		statusReadByID[snap.Ref.ID] = snap
	}
	readDesires := make([]kubeapplier.ReadDesire, 0, len(specsReadSnaps))
	for _, specsSnap := range specsReadSnaps {
		var specsRD kubeapplier.ReadDesire
		if err := specsSnap.DataTo(&specsRD); err != nil {
			return nil, fmt.Errorf("firestore transport: GetStatus %s/%s decode specs read desire %s: %w", targetCluster, groupKey, specsSnap.Ref.ID, err)
		}
		// A read target without an ApplyDesire is observed, not applied: whether
		// kube-applier ever reports on it depends on the target existing on the
		// management cluster (for example, its CRD being installed), which Gecko
		// does not control. It therefore never makes the status of the applied
		// resources stale; callers see an empty status for it instead.
		observeOnly := !appliedIDs[specsSnap.Ref.ID]
		snap, ok := statusReadByID[specsSnap.Ref.ID]
		if !ok {
			readDesires = append(readDesires, kubeapplier.ReadDesire{Spec: specsRD.Spec})
			stale = stale || !observeOnly
			continue
		}
		var rd kubeapplier.ReadDesire
		if err := snap.DataTo(&rd); err != nil {
			return nil, fmt.Errorf("firestore transport: GetStatus %s/%s decode read desire %s: %w", targetCluster, groupKey, snap.Ref.ID, err)
		}
		if rd.Status.ObservedDesireUpdateTime.Before(specsSnap.UpdateTime) && !observeOnly {
			stale = true
		}
		// Manually decode status_kubeContent (stored as map[string]any at doc root).
		if v, ok := snap.Data()["status_kubeContent"]; ok && v != nil {
			raw, err := json.Marshal(v)
			if err != nil {
				return nil, fmt.Errorf("firestore transport: GetStatus marshal status_kubeContent: %w", err)
			}
			rd.Status.KubeContent = &k8sruntime.RawExtension{Raw: raw}
		}
		readDesires = append(readDesires, rd)
	}

	resourceStatuses, err := extractResourceStatuses(readDesires)
	if err != nil {
		return nil, fmt.Errorf("firestore transport: GetStatus %s/%s: %w", targetCluster, groupKey, err)
	}

	return &transport.Status{
		Conditions:       aggregateConditions(applyDesires),
		ResourceStatuses: resourceStatuses,
		Stale:            stale,
	}, nil
}

// Delete writes one DeleteDesire document per resource and removes the
// corresponding ApplyDesire and ReadDesire documents from the specs DB.
// Resources are processed in batches to stay within Firestore's
// 500-write-per-transaction limit.
func (c *Client) Delete(ctx context.Context, targetCluster, groupKey string) error {
	mc, err := c.clients(ctx, targetCluster)
	if err != nil {
		return err
	}

	// Query all ApplyDesires for this groupKey.
	applySnaps, err := mc.specs.Collection(collectionApplyDesires).
		Where("spec.groupKey", "==", groupKey).
		Documents(ctx).GetAll()
	if err != nil {
		return fmt.Errorf("firestore transport: Delete %s/%s query apply desires: %w", targetCluster, groupKey, err)
	}

	if len(applySnaps) == 0 {
		c.log.Infof(ctx, "firestore transport: Delete %s/%s: no apply desires found, nothing to delete", targetCluster, groupKey)
		return nil
	}

	// Process in chunks to stay within Firestore's 500-write-per-transaction
	// limit. Each resource requires 3 writes (Set DeleteDesire, Delete
	// ReadDesire, Delete ApplyDesire).
	start := time.Now()
	var errs []error
	for i := 0; i < len(applySnaps); i += maxDeleteBatchSize {
		end := i + maxDeleteBatchSize
		if end > len(applySnaps) {
			end = len(applySnaps)
		}
		chunk := applySnaps[i:end]

		err := mc.specs.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
			for _, snap := range chunk {
				var ad kubeapplier.ApplyDesire
				if err := snap.DataTo(&ad); err != nil {
					return fmt.Errorf("decode apply desire: %w", err)
				}

				ref := ad.Spec.TargetItem

				// Write DeleteDesire.
				deleteID, deleteData := buildDeleteDesireDoc(groupKey, targetCluster, ref)
				deleteRef := mc.specs.Collection(collectionDeleteDesires).Doc(deleteID)
				if err := tx.Set(deleteRef, deleteData); err != nil {
					return fmt.Errorf("set delete desire: %w", err)
				}

				// Delete the ReadDesire doc (same document ID as the ApplyDesire).
				readRef := mc.specs.Collection(collectionReadDesires).Doc(snap.Ref.ID)
				if err := tx.Delete(readRef); err != nil {
					return fmt.Errorf("delete read desire: %w", err)
				}

				// Delete the ApplyDesire doc.
				if err := tx.Delete(snap.Ref); err != nil {
					return fmt.Errorf("delete apply desire: %w", err)
				}
			}
			return nil
		})
		// Count once per chunk, after RunTransaction returns: the callback above
		// is re-run on aborted transactions and must not count.
		c.rec.countWrites(kindDelete, resultOf(err), len(chunk))
		if err != nil {
			errs = append(errs, fmt.Errorf("chunk %d-%d: %w", i, end-1, err))
		}
	}
	c.rec.observeSince(start)

	if len(errs) > 0 {
		return fmt.Errorf("firestore transport: Delete %s/%s: %d chunk(s) failed: %w", targetCluster, groupKey, len(errs), errors.Join(errs...))
	}

	c.log.Infof(ctx, "firestore transport: deleted %d resources for %s/%s", len(applySnaps), targetCluster, groupKey)
	return nil
}

// ReleaseObserved removes the ReadDesires registered by Observe for the
// groupKey. A ReadDesire that shares its document ID with an ApplyDesire belongs
// to an applied resource and is left for Delete, which removes the pair together.
func (c *Client) ReleaseObserved(ctx context.Context, targetCluster, groupKey string) error {
	mc, err := c.clients(ctx, targetCluster)
	if err != nil {
		return err
	}

	readSnaps, err := mc.specs.Collection(collectionReadDesires).
		Where("spec.groupKey", "==", groupKey).
		Documents(ctx).GetAll()
	if err != nil {
		return fmt.Errorf("firestore transport: ReleaseObserved %s/%s query read desires: %w", targetCluster, groupKey, err)
	}
	if len(readSnaps) == 0 {
		return nil
	}

	applySnaps, err := mc.specs.Collection(collectionApplyDesires).
		Where("spec.groupKey", "==", groupKey).
		Documents(ctx).GetAll()
	if err != nil {
		return fmt.Errorf("firestore transport: ReleaseObserved %s/%s query apply desires: %w", targetCluster, groupKey, err)
	}
	applied := make(map[string]bool, len(applySnaps))
	for _, snap := range applySnaps {
		applied[snap.Ref.ID] = true
	}

	batch := mc.specs.BulkWriter(ctx)
	var jobs []*firestore.BulkWriterJob
	for _, snap := range readSnaps {
		if applied[snap.Ref.ID] {
			continue
		}
		job, err := batch.Delete(snap.Ref)
		if err != nil {
			return fmt.Errorf("firestore transport: ReleaseObserved %s/%s delete read desire: %w", targetCluster, groupKey, err)
		}
		jobs = append(jobs, job)
	}
	batch.Flush()
	for _, job := range jobs {
		if _, err := job.Results(); err != nil {
			return fmt.Errorf("firestore transport: ReleaseObserved %s/%s read desire write error: %w", targetCluster, groupKey, err)
		}
	}
	return nil
}

// GetDeleteStatus queries all DeleteDesire documents for the given groupKey
// and checks if all have Successful=True condition.
func (c *Client) GetDeleteStatus(ctx context.Context, targetCluster, groupKey string) (*transport.DeleteStatus, error) {
	mc, err := c.clients(ctx, targetCluster)
	if err != nil {
		return nil, err
	}

	// Query all DeleteDesires from specs DB.
	specsSnaps, err := mc.specs.Collection(collectionDeleteDesires).
		Where("spec.groupKey", "==", groupKey).
		Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("firestore transport: GetDeleteStatus %s/%s query specs: %w", targetCluster, groupKey, err)
	}

	// Also query ApplyDesires to distinguish "never started" from "completed".
	applySnaps, err := mc.specs.Collection(collectionApplyDesires).
		Where("spec.groupKey", "==", groupKey).
		Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("firestore transport: GetDeleteStatus %s/%s query apply desires: %w", targetCluster, groupKey, err)
	}

	if len(specsSnaps) == 0 {
		// No DeleteDesires found.
		// If ApplyDesires exist, deletion never started (controller must call Delete).
		// If no ApplyDesires, deletion completed.
		return &transport.DeleteStatus{
			AllSuccessful:     len(applySnaps) == 0,
			PendingCount:      0,
			TotalCount:        0,
			ApplyDesiresCount: len(applySnaps),
			FailedCount:       0,
		}, nil
	}

	statusSnaps, err := mc.status.Collection(collectionDeleteDesires).
		Where("spec.groupKey", "==", groupKey).
		Documents(ctx).GetAll()
	if err != nil {
		return nil, fmt.Errorf("firestore transport: GetDeleteStatus %s/%s query status: %w", targetCluster, groupKey, err)
	}

	specUpdateTimes := make(map[string]time.Time, len(specsSnaps))
	specRefs := make(map[string]string, len(specsSnaps))
	for _, snap := range specsSnaps {
		specUpdateTimes[snap.Ref.ID] = snap.UpdateTime
		var dd kubeapplier.DeleteDesire
		if err := snap.DataTo(&dd); err != nil {
			return nil, fmt.Errorf("firestore transport: GetDeleteStatus %s/%s decode spec: %w", targetCluster, groupKey, err)
		}
		specRefs[snap.Ref.ID] = transport.ResourceKey(
			dd.Spec.TargetItem.Group, dd.Spec.TargetItem.Version, dd.Spec.TargetItem.Resource,
			dd.Spec.TargetItem.Namespace, dd.Spec.TargetItem.Name)
	}

	successful := make(map[string]bool, len(statusSnaps))
	failures := make(map[string]transport.DeleteFailure, len(statusSnaps))
	for _, snap := range statusSnaps {
		var dd kubeapplier.DeleteDesire
		if err := snap.DataTo(&dd); err != nil {
			return nil, fmt.Errorf("firestore transport: GetDeleteStatus %s/%s decode: %w", targetCluster, groupKey, err)
		}
		// Only trust status documents that observe the current spec revision;
		// stale status is neither successful nor classifiable as failed.
		if !dd.Status.ObservedDesireUpdateTime.Equal(specUpdateTimes[snap.Ref.ID]) {
			continue
		}
		ok, failure := classifyDeleteDesire(dd.Status.Conditions)
		if ok {
			successful[snap.Ref.ID] = true
		} else if failure != nil {
			failures[snap.Ref.ID] = *failure
		}
	}

	pending := 0
	failed := 0
	var pendingResources []string
	var failureDetails []transport.DeleteFailure
	for _, snap := range specsSnaps {
		if successful[snap.Ref.ID] {
			continue
		}
		pending++
		ref := specRefs[snap.Ref.ID]
		if len(pendingResources) < maxReportedPendingResources {
			pendingResources = append(pendingResources, ref)
		}
		if f, ok := failures[snap.Ref.ID]; ok {
			failed++
			if len(failureDetails) < maxReportedFailures {
				f.Resource = ref
				failureDetails = append(failureDetails, f)
			}
		}
	}

	return &transport.DeleteStatus{
		AllSuccessful:     pending == 0,
		PendingCount:      pending,
		TotalCount:        len(specsSnaps),
		ApplyDesiresCount: len(applySnaps),
		FailedCount:       failed,
		Failures:          failureDetails,
		PendingResources:  pendingResources,
	}, nil
}

// classifyDeleteDesire reports whether a DeleteDesire status records a
// successful delete, and the failure details when kube-applier-gcp reported
// an explicit error. A delete that is neither successful nor failed is still
// waiting for the object to disappear from the target cluster.
func classifyDeleteDesire(conditions []metav1.Condition) (successful bool, failure *transport.DeleteFailure) {
	var degraded *metav1.Condition
	for i := range conditions {
		cond := &conditions[i]
		switch cond.Type {
		case kubeapplier.ConditionTypeSuccessful:
			if cond.Status == metav1.ConditionTrue {
				return true, nil
			}
			if cond.Status == metav1.ConditionFalse &&
				(cond.Reason == kubeapplier.ConditionReasonKubeAPIError || cond.Reason == kubeapplier.ConditionReasonPreCheckFailed) {
				failure = &transport.DeleteFailure{Reason: cond.Reason, Message: cond.Message}
			}
		case kubeapplier.ConditionTypeDegraded:
			if cond.Status == metav1.ConditionTrue && cond.Reason == kubeapplier.ConditionReasonFailed {
				degraded = cond
			}
		}
	}
	if failure == nil && degraded != nil {
		failure = &transport.DeleteFailure{Reason: degraded.Reason, Message: degraded.Message}
	}
	return false, failure
}

// CleanupDeleteDesires removes all DeleteDesire spec documents for the given
// groupKey.
//
// Gecko has read-only access to the status database, so it must not delete
// status documents here. kube-applier-gcp removes the corresponding status
// documents after it observes that their spec documents are gone.
func (c *Client) CleanupDeleteDesires(ctx context.Context, targetCluster, groupKey string) error {
	mc, err := c.clients(ctx, targetCluster)
	if err != nil {
		return err
	}

	specsSnaps, err := mc.specs.Collection(collectionDeleteDesires).
		Where("spec.groupKey", "==", groupKey).
		Documents(ctx).GetAll()
	if err != nil {
		return fmt.Errorf("firestore transport: CleanupDeleteDesires %s/%s query specs: %w", targetCluster, groupKey, err)
	}

	if len(specsSnaps) == 0 {
		c.log.Infof(ctx, "firestore transport: CleanupDeleteDesires %s/%s: no delete desires found", targetCluster, groupKey)
		return nil
	}

	// Delete in batches (Firestore batch write limit = 500).
	specsBatch := mc.specs.BulkWriter(ctx)
	var specsJobs []*firestore.BulkWriterJob

	for _, snap := range specsSnaps {
		job, err := specsBatch.Delete(snap.Ref)
		if err != nil {
			return fmt.Errorf("firestore transport: CleanupDeleteDesires %s/%s delete specs: %w", targetCluster, groupKey, err)
		}
		specsJobs = append(specsJobs, job)
	}

	specsBatch.Flush()

	// Check job results.
	for _, job := range specsJobs {
		if _, err := job.Results(); err != nil {
			return fmt.Errorf("firestore transport: CleanupDeleteDesires %s/%s specs write error: %w", targetCluster, groupKey, err)
		}
	}

	c.log.Infof(ctx, "firestore transport: cleaned up %d delete desire specs for %s/%s", len(specsSnaps), targetCluster, groupKey)
	return nil
}

// Close closes all cached Firestore clients. Call on shutdown.
func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, mc := range c.cache {
		mc.specs.Close()
		mc.status.Close()
	}
	c.cache = make(map[string]*mcClients)
}
