# Control-plane version upgrades

Customers update the existing Cluster's `spec.release.version`. A `major.minor`
request such as `4.23` selects the newest eligible advertised release in that
minor and the selected channel. Complete versions, including prereleases, are
also accepted. Initial installation selects minor requests from the mirrored
Version catalog because no HostedCluster upgrade feedback exists yet.

Cluster uses `ClusterReleaseSpec`, independently of `NodePoolReleaseSpec`.
NodePools continue to require complete versions until their resolver supports
minor selection. Both release objects keep the same JSON fields.

The controller normalizes a customer minor request to its concrete target in spec before
approval. `status.hostedClusterResult.version` remains the actual observed
version. Clients can display that as **Version**, and a differing spec version as
**Target Version**, including while the upgrade waits for health or capacity.
A normalized target stays pinned; newly advertised patches do not replace it.

`ControlPlaneUpgradeAccepted=True` and the exact
`status.controlPlaneUpgrade.targetVersion` authorize rollout. Version resolution
and HostedCluster application continue maintaining the observed release until
this approval is durably recorded. Accepted release settings are locked by API
validation; pending settings remain editable. Returning a pending target to the
observed full version cancels it. Unrelated Cluster changes remain permitted.

Manual intent bypasses maintenance timing, but retains health and advertised-edge
and catalog/channel checks. Automatic selection retains fleet-minor authorization,
maintenance exclusions, and the exact critical-patch override. After a rollout
completes, a later automatic patch waits for the next configured window opening,
even if the previous window is still open. Without a window, upgrades remain
permitted at any time outside exclusions.

Automation records its source and approval before changing spec. During
`PreparingAutomaticUpgrade`, the release is locked but installers keep the
observed version. Normalization then records final approval against the new
spec generation. A failed write or restart cannot turn that automatic operation
into a manual maintenance bypass. Before automatic admission, a customer's
version change is always manual, even if an older automatic selection names the
same target. A matching historical version never determines request source.

The HostedCluster installer records `ControlPlaneUpgradeSubmitted=Unknown`
before dispatch and `True` after acknowledgement. A confirmed preparation failure
before dispatch releases the approval lock so a customer can correct or cancel
the target. Manual desired versions stay saved. For an automatic preparation
failure, the controller restores the observed version in spec before unlocking;
the unsubmitted platform-selected target cannot later be mistaken for manual intent. Unknown or successful dispatch keeps the lock until healthy
completion. Recovery after a dispatched, failed upgrade requires operational
intervention; changing the desired release is not an implicit rollback.

An unconfirmed transport delivery reports
`ControlPlaneUpgradeSubmitted=Unknown` with reason `DispatchUnconfirmed` and
retries the same approved target through the normal controller error backoff.
There is no overall delivery retry deadline or attempt limit. A later transport
error does not reset an already confirmed Submitted=True. Transport error details
stay in controller logs; the public condition uses a fixed message.

After dispatch starts, upgrade progress is Unknown until HostedCluster feedback
names the approved target, rather than inferred from the previous release's
conditions. An explicit `ClusterVersionReleaseAccepted=False` reports
`ReleaseNotAccepted`; missing or Unknown acceptance feedback retains that failure.
Matching affirmative acceptance clears the current error. Progress and health are
evaluated independently: missing or Unknown `ClusterVersionProgressing` keeps
upgrade progress Unknown, and missing or Unknown `HostedClusterDegraded` keeps
upgrade degradation Unknown. Ingress-only feedback supplies neither signal.
Reported HostedCluster degradation is visible without treating it as a terminal
release rejection or stopping observation.

Gecko-approved and adopted rollouts share the same completion check: matching
versions, affirmative availability and no degradation, and
`ClusterVersionProgressing=False`. An adopted rollout keeps
`ControlPlaneUpgradeAccepted=False/WaitingForCurrentUpgrade`, which
retains the release lock until the controller records healthy completion. Matching
version strings alone cannot release it, including after a restart. Observation
does not approve or rewrite the different release requested in spec.

An adopted observation follows a valid newer HostedCluster desired version,
including when polling misses an intermediate rollout. The newer target replaces
the previous observation without marking the old target complete or carrying its
failure forward. Missing, invalid, or older desired feedback retains the current
target and waits for matching feedback. Adoption stays observation-only even when
the target matches spec, so later external advances can still be followed.
Upgrades approved by Gecko retain their exact approved target. Both paths require
matching healthy feedback before completion.

An unsubmitted automatic upgrade retains its approved target during catalog
rejection and retries version resolution every five minutes. The upgrade
controller rechecks health and maintenance while waiting. After 20 minutes it
records `VersionCatalogWaitExpired`, restores the observed release, and unlocks
release settings. The persisted wait time survives restarts and unrelated spec
changes. Terminal manifest failures remain `PreparationFailed` until the spec is
corrected; already-dispatched rollouts keep their retry protection.

`WithAdmissionGate` is the internal integration point for future progressive
rollout capacity. A denied gate retains normalized customer intent in spec and reports
`WaitingForUpgradeCapacity`. The default permits upgrades: this change does not
implement a fleet-wide semaphore, quota, reservation, or release coordinator.
A future gate must reserve capacity idempotently for the Cluster and target,
including retries after an approval-write conflict.
Once approved, delivery retries and error observation retain that same admission
and do not call the gate again. A future reservation coordinator must retain the
slot through uncertain delivery and post-dispatch failure, releasing it only
after matching healthy completion or proven pre-dispatch cancellation. Reporting
an error or exhausting a transport request's deadline does not release capacity.

This API represents current desired configuration and conditions. It has no
separate upgrade-request resource, operation queue, or attempt history.
