package main

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"

	"github.com/openshift-online/gecko/orlop/pkg/apiserver"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestClusterInfraIDUniqueness(t *testing.T) {
	scheme := getPrivateScheme()
	factory := newSharedMemoryStorageFactory()
	gvk := privatev1.GroupVersion.WithKind("Cluster")
	store, err := factory(apiserver.GroupKindResourceType(gvk.GroupKind()), scheme, gvk)
	if err != nil {
		t.Fatal(err)
	}
	cluster := func(namespace, name, infraID string) *privatev1.Cluster {
		c := &privatev1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: "test-uid"}}
		c.Spec.SafeName = privatev1.DefaultSafeName(c.Name, c.UID)
		c.Spec.InfraID = infraID
		c.SetGroupVersionKind(gvk)
		return c
	}
	first := cluster("project-a", "test1", "test1")
	if err := store.Create(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	validator, err := newClusterInfraIDValidator(factory, scheme)
	if err != nil {
		t.Fatal(err)
	}
	privatev1.SetValidatorDeps(privatev1.ValidatorDeps{ValidateClusterInfraID: validator.Validate})
	t.Cleanup(func() { privatev1.SetValidatorDeps(privatev1.ValidatorDeps{}) })

	second := cluster("project-b", "test1a", "test1")
	if err := second.ValidateCreate(t.Context()); err == nil || err.Error() != "spec.infraID is already in use" {
		t.Fatalf("duplicate infra ID create error = %v", err)
	}
	second.Spec.InfraID = "test2"
	if err := second.ValidateCreate(t.Context()); err != nil {
		t.Fatalf("distinct infra ID create: %v", err)
	}
	second.Spec.InfraID = ""
	if err := second.ValidateCreate(t.Context()); err != nil {
		t.Fatalf("omitted infra ID create: %v", err)
	}
	if err := first.ValidateUpdate(t.Context(), first.DeepCopy()); err != nil {
		t.Fatalf("existing cluster update: %v", err)
	}
	backfill := cluster("project-b", "backfill", "")
	withInfraID := backfill.DeepCopy()
	withInfraID.Spec.InfraID = "test1"
	if err := withInfraID.ValidateUpdate(t.Context(), backfill); err == nil || err.Error() != "spec.infraID is already in use" {
		t.Fatalf("duplicate infra ID backfill error = %v", err)
	}
}

//nolint:kubeapilinter // Test store fields are not serialized API fields.
type clusterListResultStore struct {
	storage.ResourceStore
	list client.ObjectList
	err  error
}

func (s clusterListResultStore) List(context.Context, storage.ListOptions) (client.ObjectList, error) {
	return s.list, s.err
}

func TestClusterInfraIDValidatorFailureLogs(t *testing.T) {
	var logs bytes.Buffer
	previousOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousOutput) })

	for _, tc := range []struct {
		name, wantLog string
		list          client.ObjectList
		err           error
	}{
		{
			name:    "storage failure",
			err:     errors.New("SECRET customer value"),
			wantLog: "list failed",
		},
		{
			name:    "unexpected list type",
			list:    &privatev1.VersionList{},
			wantLog: "unexpected list type *v1.VersionList",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			validator := clusterInfraIDValidator{clusters: clusterListResultStore{list: tc.list, err: tc.err}}
			err := validator.Validate(t.Context(), "SECRET infra ID")
			if err == nil || err.Error() != "could not verify spec.infraID uniqueness" {
				t.Fatalf("validation error = %v", err)
			}
			if !strings.Contains(logs.String(), tc.wantLog) || strings.Contains(logs.String(), "SECRET") {
				t.Fatalf("unexpected log: %s", logs.String())
			}
		})
	}
}
