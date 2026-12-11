package v1_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-logr/logr"

	"github.com/openshift-online/gecko/orlop/pkg/apiserver/conversion"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/handlers"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage/memory"
	privatev1 "github.com/openshift-online/gecko/platform-api/api/private/v1"
	publicv1 "github.com/openshift-online/gecko/platform-api/api/public/v1"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// The name a customer tried to use for a NodePool; a real Kubernetes
// apiserver rejects it, so Gecko must reject it at admission too instead of
// failing later when the hypershift NodePool CR is applied.
const invalidPoolName = "bm1211-npB"

func nameValidationSchemes(t *testing.T) (privateScheme, publicScheme *runtime.Scheme) {
	t.Helper()
	privateScheme, publicScheme = runtime.NewScheme(), runtime.NewScheme()
	if err := privatev1.AddToScheme(privateScheme); err != nil {
		t.Fatal(err)
	}
	if err := publicv1.AddToScheme(publicScheme); err != nil {
		t.Fatal(err)
	}
	return privateScheme, publicScheme
}

func nameValidationBody(t *testing.T, name string) []byte {
	t.Helper()
	typed := &publicv1.NodePool{
		TypeMeta:   metav1.TypeMeta{APIVersion: privatev1.GroupVersion.String(), Kind: "NodePool"},
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: publicv1.NodePoolSpec{
			ClusterID: "example", Release: publicv1.NodePoolReleaseSpec{Version: "4.22.14", ChannelGroup: "stable"},
			Platform: publicv1.NodePoolPlatformSpec{Type: "GCP", GCP: &publicv1.GCPNodePoolPlatform{MachineType: "n2-standard-4", Zone: "us-central1-a", Subnet: "workers"}},
		},
	}
	data, err := json.Marshal(typed)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func postPool(t *testing.T, router *chi.Mux, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/apis/gcp.managed.openshift.io/v1/namespaces/customer/nodepools", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	return response
}

func assertPoolNameRejected(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("create: status=%d body=%s", rr.Code, rr.Body.String())
	}
	for _, want := range []string{"invalid metadata", "lowercase RFC 1123 subdomain"} {
		if !strings.Contains(rr.Body.String(), want) {
			t.Errorf("expected response containing %q, got: %s", want, rr.Body.String())
		}
	}
}

func TestNodePoolInvalidNameRejectedOnPublicAPI(t *testing.T) {
	privateScheme, publicScheme := nameValidationSchemes(t)
	gvk := privatev1.GroupVersion.WithKind("NodePool")
	store := memory.NewMemoryStore("nodepools", privateScheme, gvk)
	converter := conversion.NewConverter(publicScheme, privateScheme, "")
	handler := handlers.NewConvertingResourceHandler(store, maintenanceClusterSchemaProcessor(t, publicv1.NodePoolSchemaYAML), converter, gvk, "nodepools", publicScheme, privateScheme, nil, logr.Discard())
	router := chi.NewRouter()
	router.Post("/apis/gcp.managed.openshift.io/v1/namespaces/{namespace}/nodepools", handler.Create)

	rr := postPool(t, router, nameValidationBody(t, invalidPoolName))
	assertPoolNameRejected(t, rr)
	if obj, err := store.Get(t.Context(), "customer", invalidPoolName); err == nil {
		t.Fatalf("expected no object stored after rejected create, got %#v", obj)
	}

	// Control: the lowercased name must still be accepted.
	rr = postPool(t, router, nameValidationBody(t, "bm1211-npb"))
	if rr.Code != http.StatusCreated {
		t.Fatalf("valid create: status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestNodePoolInvalidNameRejectedOnPrivateAPI(t *testing.T) {
	privateScheme, _ := nameValidationSchemes(t)
	gvk := privatev1.GroupVersion.WithKind("NodePool")
	store := memory.NewMemoryStore("nodepools", privateScheme, gvk)
	handler := handlers.NewResourceHandler(store, maintenanceClusterSchemaProcessor(t, privatev1.NodePoolSchemaYAML), gvk, "nodepools", privateScheme, logr.Discard())
	router := chi.NewRouter()
	router.Post("/apis/gcp.managed.openshift.io/v1/namespaces/{namespace}/nodepools", handler.Create)

	pool := privatev1.NodePool{
		TypeMeta:   metav1.TypeMeta{APIVersion: gvk.GroupVersion().String(), Kind: "NodePool"},
		ObjectMeta: metav1.ObjectMeta{Name: invalidPoolName},
		Spec: privatev1.NodePoolSpec{
			ClusterID: "example", Release: privatev1.NodePoolReleaseSpec{Version: "4.22.14", ChannelGroup: "stable"},
			Platform: privatev1.NodePoolPlatformSpec{Type: "GCP", GCP: &privatev1.GCPNodePoolPlatform{MachineType: "n2-standard-4", Zone: "us-central1-a", Subnet: "workers"}},
		},
	}
	data, err := json.Marshal(pool)
	if err != nil {
		t.Fatal(err)
	}

	rr := postPool(t, router, data)
	assertPoolNameRejected(t, rr)
	if obj, err := store.Get(t.Context(), "customer", invalidPoolName); err == nil {
		t.Fatalf("expected no object stored after rejected create, got %#v", obj)
	}
}
