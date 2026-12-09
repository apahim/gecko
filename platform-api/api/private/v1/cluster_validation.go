package v1

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	maxControlPlaneMaintenanceExclusions        = 3
	maxControlPlaneMaintenanceExclusionDuration = 30 * 24 * time.Hour
)

var validControlPlaneMaintenanceDays = map[string]struct{}{
	"monday":    {},
	"tuesday":   {},
	"wednesday": {},
	"thursday":  {},
	"friday":    {},
	"saturday":  {},
	"sunday":    {},
}

// slugPattern matches controller-allocated DNS slugs: 8 hex characters from
// the cluster UID hash with up to 4 collision-discriminator characters, or
// the "user" value backfilled onto clusters that predate the slug-controller.
var slugPattern = regexp.MustCompile(`^(user|[a-f0-9]{8}[a-z]{0,4})$`)

// Default sets private, system-derived defaults for Cluster.
func (c *Cluster) Default(_ context.Context) error {
	if c.Spec.SafeName == "" {
		c.Spec.SafeName = DefaultSafeName(c.Name, c.UID)
	}
	return nil
}

// ValidateCreate validates Cluster creation.
func (c *Cluster) ValidateCreate(ctx context.Context) error {
	if c.Spec.SafeName != DefaultSafeName(c.Name, c.UID) {
		return fmt.Errorf("spec.safeName must be the default safe name for metadata.name")
	}
	if err := c.validateSlug(nil); err != nil {
		return err
	}
	if err := c.validateIngressEmail(); err != nil {
		return err
	}
	if err := c.validateCreateRelease(ctx); err != nil {
		return err
	}
	if err := c.validateIAM(ctx, nil); err != nil {
		return err
	}
	if err := c.validateMaintenanceConfig(true); err != nil {
		return err
	}
	return c.validateInfraIDUniqueness(ctx, nil)
}

// validateCreateRelease applies the server-controlled create policy. Standalone
// callers without the create callback retain their existing catalog validation.
func (c *Cluster) validateCreateRelease(ctx context.Context) error {
	validate := getValidatorDeps().ValidateClusterCreateRelease
	if validate == nil {
		return c.validateReleaseCatalog(ctx)
	}
	group := c.Spec.Release.ChannelGroup
	if group == "" {
		group = defaultReleaseChannelGroup
	}
	return validate(ctx, c.Spec.Release.Version, group)
}

// defaultReleaseChannelGroup mirrors the controller-side default for Clusters
// that omit spec.release.channelGroup.
const defaultReleaseChannelGroup = "stable"

// validateReleaseCatalog rejects release requests that the platform Version
// catalog definitively does not offer. It is a no-op when the server has not
// installed a storage-backed checker, preserving standalone validation tests.
func (c *Cluster) validateReleaseCatalog(ctx context.Context) error {
	validate := getValidatorDeps().ValidateClusterRelease
	if validate == nil || c.Spec.Release.Version == "" {
		return nil
	}
	channelGroup := c.Spec.Release.ChannelGroup
	if channelGroup == "" {
		channelGroup = defaultReleaseChannelGroup
	}
	return validate(ctx, c.Spec.Release.Version, channelGroup)
}

// ValidateUpdate validates Cluster updates.
func (c *Cluster) ValidateUpdate(ctx context.Context, oldObj runtime.Object) error {
	oldCluster, ok := oldObj.(*Cluster)
	if !ok {
		return fmt.Errorf("expected old object to be *Cluster, got %T", oldObj)
	}
	if err := c.validateSlug(oldCluster); err != nil {
		return err
	}
	if err := c.validateInfraIDUniqueness(ctx, oldCluster); err != nil {
		return err
	}
	if err := c.validateIAM(ctx, oldCluster); err != nil {
		return err
	}
	// Previously accepted timing configurations must not block unrelated spec
	// changes or controller status writes. Public updates have already applied
	// omission/preservation semantics before reaching this validator.
	enforceSchedulingLimits := !sameMaintenanceTiming(c.Spec.Maintenance, oldCluster.Spec.Maintenance)
	if err := c.validateReleaseUpdate(ctx, oldCluster); err != nil {
		return err
	}

	if oldCluster.Spec.SafeName == "" {
		if c.Spec.SafeName != DefaultSafeName(c.Name, c.UID) {
			return fmt.Errorf("spec.safeName must be the default safe name for metadata.name")
		}
		if err := c.validateIngressEmail(); err != nil {
			return err
		}
		return c.validateMaintenanceConfig(enforceSchedulingLimits)
	}
	if c.Spec.SafeName != oldCluster.Spec.SafeName {
		return fmt.Errorf("spec.safeName is immutable")
	}
	if err := c.validateIngressEmail(); err != nil {
		return err
	}
	return c.validateMaintenanceConfig(enforceSchedulingLimits)
}

func (c *Cluster) validateInfraIDUniqueness(ctx context.Context, old *Cluster) error {
	if c.Spec.InfraID == "" || (old != nil && old.Spec.InfraID == c.Spec.InfraID) {
		return nil
	}
	if validate := getValidatorDeps().ValidateClusterInfraID; validate != nil {
		return validate(ctx, c.Spec.InfraID)
	}
	return nil
}

// validateIngressEmail verifies that a configured ingress service account
// belongs to the cluster's GCP project, matching HyperShift's API validation.
func (c *Cluster) validateIngressEmail() error {
	gcp := c.Spec.Platform.GCP
	if gcp == nil || gcp.WorkloadIdentity.ServiceAccountsRef == nil {
		return nil
	}
	email := gcp.WorkloadIdentity.ServiceAccountsRef.IngressEmail
	if email == nil || *email == "" {
		return nil
	}
	suffix := "@" + gcp.ProjectID + ".iam.gserviceaccount.com"
	if !strings.HasSuffix(*email, suffix) {
		return fmt.Errorf("spec.platform.gcp.workloadIdentity.serviceAccountsRef.ingressEmail must belong to project %q", gcp.ProjectID)
	}
	return nil
}

// validateSlug enforces the slug lifecycle: empty at creation, backfilled by
// the slug-controller only in the documented format, and immutable once set.
// A nil old object means the Cluster is being created.
func (c *Cluster) validateSlug(old *Cluster) error {
	if old == nil {
		if c.Spec.Slug != "" {
			return fmt.Errorf("spec.slug must be empty at creation; it is allocated by the platform")
		}
		return nil
	}
	if old.Spec.Slug != "" {
		if c.Spec.Slug != old.Spec.Slug {
			return fmt.Errorf("spec.slug is immutable")
		}
		return nil
	}
	if c.Spec.Slug != "" && !slugPattern.MatchString(c.Spec.Slug) {
		return fmt.Errorf("spec.slug must match %s", slugPattern.String())
	}
	return nil
}

// ValidateDelete validates Cluster deletion.
func (c *Cluster) ValidateDelete(_ context.Context) error {
	return nil
}

// sameMaintenanceTiming compares the effective timing settings, ignoring the
// private emergency pin and the order of set/map lists. Normalize copies so
// validation never changes either object.
func sameMaintenanceTiming(a, b *ClusterMaintenanceSpec) bool {
	normalize := func(m *ClusterMaintenanceSpec) ClusterMaintenanceSpec {
		var normalized ClusterMaintenanceSpec
		if m == nil {
			return normalized
		}
		if m.Window != nil {
			normalized.Window = m.Window.DeepCopy()
			slices.Sort(normalized.Window.Recurrence.DaysOfWeek)
		}
		if m.Exclusions != nil && len(*m.Exclusions) > 0 {
			exclusions := slices.Clone(*m.Exclusions)
			slices.SortFunc(exclusions, func(a, b ControlPlaneMaintenanceExclusion) int { return strings.Compare(a.Name, b.Name) })
			normalized.Exclusions = &exclusions
		}
		return normalized
	}
	return apiequality.Semantic.DeepEqual(normalize(a), normalize(b))
}

// validateMaintenanceConfig always applies the existing structural checks.
// New scheduling limits apply on creation or when the timing settings change.
func (c *Cluster) validateMaintenanceConfig(enforceSchedulingLimits bool) error {
	m := c.Spec.Maintenance
	if m == nil {
		return nil
	}
	var exclusions []ControlPlaneMaintenanceExclusion
	if m.Exclusions != nil {
		exclusions = *m.Exclusions
	}
	if enforceSchedulingLimits {
		if len(exclusions) > maxControlPlaneMaintenanceExclusions {
			return fmt.Errorf("spec.maintenance.exclusions must contain at most 3 exclusions")
		}
		for i, exclusion := range exclusions {
			if exclusion.EndTime.Sub(exclusion.StartTime.Time) > maxControlPlaneMaintenanceExclusionDuration {
				return fmt.Errorf("spec.maintenance.exclusions[%d] must not exceed 30 days", i)
			}
		}
	}

	if window := m.Window; window != nil {
		if window.DurationSeconds < 60 || window.DurationSeconds > 86400 {
			return fmt.Errorf("spec.maintenance.window.durationSeconds must be between 60 and 86400")
		}
		if window.Recurrence.Frequency != "weekly" {
			return fmt.Errorf("spec.maintenance.window.recurrence.frequency must be weekly")
		}
		if len(window.Recurrence.DaysOfWeek) == 0 {
			return fmt.Errorf("spec.maintenance.window.recurrence.daysOfWeek must contain at least one day")
		}

		seenDays := make(map[string]struct{}, len(window.Recurrence.DaysOfWeek))
		for _, day := range window.Recurrence.DaysOfWeek {
			if _, valid := validControlPlaneMaintenanceDays[day]; !valid {
				return fmt.Errorf("spec.maintenance.window.recurrence.daysOfWeek contains invalid day %q", day)
			}
			if _, duplicate := seenDays[day]; duplicate {
				return fmt.Errorf("spec.maintenance.window.recurrence.daysOfWeek contains duplicate day %q", day)
			}
			seenDays[day] = struct{}{}
		}
	}

	seenExclusions := make(map[string]struct{}, len(exclusions))
	for i, exclusion := range exclusions {
		if strings.TrimSpace(exclusion.Name) == "" {
			return fmt.Errorf("spec.maintenance.exclusions[%d].name must not be empty", i)
		}
		if _, duplicate := seenExclusions[exclusion.Name]; duplicate {
			return fmt.Errorf("spec.maintenance.exclusions contains duplicate name %q", exclusion.Name)
		}
		if !exclusion.EndTime.After(exclusion.StartTime.Time) {
			return fmt.Errorf("spec.maintenance.exclusions[%d].endTime must be after startTime", i)
		}
		seenExclusions[exclusion.Name] = struct{}{}
	}

	if enforceSchedulingLimits {
		return validateMaintenanceAvailability(m.Window, exclusions, time.Now())
	}
	return nil
}
