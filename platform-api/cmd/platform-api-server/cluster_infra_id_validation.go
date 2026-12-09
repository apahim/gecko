package main

import (
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/openshift-online/gecko/orlop/pkg/apiserver"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

//nolint:kubeapilinter // Runtime storage dependency is not a serialized API field.
type clusterInfraIDValidator struct {
	clusters storage.ResourceStore
}

func newClusterInfraIDValidator(factory apiserver.StorageFactory, scheme *runtime.Scheme) (*clusterInfraIDValidator, error) {
	gvk := privatev1.GroupVersion.WithKind("Cluster")
	store, err := factory(apiserver.GroupKindResourceType(gvk.GroupKind()), scheme, gvk)
	if err != nil {
		return nil, fmt.Errorf("create Cluster infra ID validation store: %w", err)
	}
	if store == nil {
		return nil, errors.New("create Cluster infra ID validation store: nil store")
	}
	return &clusterInfraIDValidator{clusters: store}, nil
}

func (v *clusterInfraIDValidator) Validate(ctx context.Context, infraID string) error {
	list, err := v.clusters.List(ctx, storage.ListOptions{
		ListOptions:  metav1.ListOptions{Limit: 1},
		FieldFilters: map[string]string{"spec.infraID": infraID},
	})
	if err != nil {
		log.Printf("Cluster infra ID uniqueness check: list failed (%T)", err)
		return errors.New("could not verify spec.infraID uniqueness")
	}
	clusters, ok := list.(*privatev1.ClusterList)
	if !ok {
		log.Printf("Cluster infra ID uniqueness check: unexpected list type %T", list)
		return errors.New("could not verify spec.infraID uniqueness")
	}
	if len(clusters.Items) > 0 {
		return errors.New("spec.infraID is already in use")
	}
	return nil
}
