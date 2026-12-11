package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openshift-online/gecko/orlop/pkg/apiserver/constants"
	"github.com/openshift-online/gecko/orlop/pkg/apiserver/storage/memory"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const invalidName = "bm1211-npB"

// newNamedRouteRequest builds a request with the given URL name routed
// through chi, mirroring newRouteRequest with a configurable name.
func newNamedRouteRequest(t *testing.T, method, body, name string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, "/test", strings.NewReader(body))
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add(constants.URLParamNamespace, "default")
	if name != "" {
		rctx.URLParams.Add(constants.URLParamName, name)
	}
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
}

func createBody(name, generateName, field string) string {
	metadata := map[string]interface{}{}
	if name != "" {
		metadata["name"] = name
	}
	if generateName != "" {
		metadata["generateName"] = generateName
	}
	body, err := json.Marshal(map[string]interface{}{
		"apiVersion": validatingObjectGVK.GroupVersion().String(),
		"kind":       validatingObjectGVK.Kind,
		"metadata":   metadata,
		"spec":       map[string]interface{}{"field": field},
	})
	if err != nil {
		panic(err)
	}
	return string(body)
}

func responseContains(t *testing.T, rr *httptest.ResponseRecorder, want string) {
	t.Helper()
	if !strings.Contains(rr.Body.String(), want) {
		t.Errorf("expected response containing %q, got: %s", want, rr.Body.String())
	}
}

func assertNameError(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	responseContains(t, rr, "invalid metadata")
	responseContains(t, rr, "metadata.name: Invalid value")
	responseContains(t, rr, "lowercase RFC 1123 subdomain")
}

// The generic name check that real Kubernetes apiservers apply must also
// run on Gecko's write paths: a name like "bm1211-npB" would otherwise be
// accepted here and rejected only when a controller applies the object to a
// real Kubernetes cluster.
func TestCreateRejectsInvalidObjectName(t *testing.T) {
	handler, store := newValidatingObjectHandler(t)

	rr := httptest.NewRecorder()
	handler.Create(rr, newNamedRouteRequest(t, http.MethodPost, createBody(invalidName, "", "value"), ""))

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("Create status = %d, want %d, body: %s", rr.Code, http.StatusBadRequest, rr.Body.String())
	}
	assertNameError(t, rr)
	if _, err := store.Get(t.Context(), "default", invalidName); err == nil {
		t.Fatal("expected no object stored after rejected create")
	}
}

func TestCreateAcceptsValidObjectName(t *testing.T) {
	handler, store := newValidatingObjectHandler(t)

	rr := httptest.NewRecorder()
	handler.Create(rr, newNamedRouteRequest(t, http.MethodPost, createBody("bm1211-npb", "", "value"), ""))

	if rr.Code != http.StatusCreated {
		t.Fatalf("Create status = %d, want %d, body: %s", rr.Code, http.StatusCreated, rr.Body.String())
	}
	if _, err := store.Get(t.Context(), "default", "bm1211-npb"); err != nil {
		t.Fatalf("expected stored object after create: %v", err)
	}
}

// An empty name with generateName is the flow where storage fills in the
// name; the name check must not reject it before the name is generated.
func TestCreateGenerateNameStillWorks(t *testing.T) {
	handler, _ := newValidatingObjectHandler(t)

	rr := httptest.NewRecorder()
	handler.Create(rr, newNamedRouteRequest(t, http.MethodPost, createBody("", "np-gen-", "value"), ""))

	if rr.Code != http.StatusCreated {
		t.Fatalf("Create status = %d, want %d, body: %s", rr.Code, http.StatusCreated, rr.Body.String())
	}
	var created unstructured.Unstructured
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("failed to parse created object: %v", err)
	}
	name := created.GetName()
	if !strings.HasPrefix(name, "np-gen-") || len(name) <= len("np-gen-") {
		t.Fatalf("expected a generated name with prefix np-gen- and a suffix, got %q", name)
	}
}

// Updates and patches of an object stored before the rule existed must also
// be rejected, mirroring upstream ValidateObjectMeta on update.
func TestUpdateRejectsStoredInvalidObjectName(t *testing.T) {
	handler, store := newValidatingObjectHandler(t)
	seedInvalidNamedObject(t, store)

	body, err := json.Marshal(map[string]interface{}{
		"apiVersion": validatingObjectGVK.GroupVersion().String(),
		"kind":       validatingObjectGVK.Kind,
		"metadata":   map[string]interface{}{"name": invalidName, "namespace": "default"},
		"spec":       map[string]interface{}{"field": "new-value"},
	})
	if err != nil {
		t.Fatal(err)
	}

	rr := httptest.NewRecorder()
	handler.Update(rr, newNamedRouteRequest(t, http.MethodPut, string(body), invalidName))

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("Update status = %d, want %d, body: %s", rr.Code, http.StatusBadRequest, rr.Body.String())
	}
	assertNameError(t, rr)
}

func TestPatchRejectsStoredInvalidObjectName(t *testing.T) {
	handler, store := newValidatingObjectHandler(t)
	seedInvalidNamedObject(t, store)

	req := newNamedRouteRequest(t, http.MethodPatch, `{"spec":{"field":"patched"}}`, invalidName)
	req.Header.Set("Content-Type", "application/merge-patch+json")

	rr := httptest.NewRecorder()
	handler.Patch(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("Patch status = %d, want %d, body: %s", rr.Code, http.StatusBadRequest, rr.Body.String())
	}
	assertNameError(t, rr)
}

func TestApplyRejectsInvalidObjectName(t *testing.T) {
	h, store := newApplyValidationHandler(t)

	rr := applyValidationRequest(h, invalidName, applyConfigBody(invalidName, "original"), false)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for apply rejected by the name rule, got %d: %s", rr.Code, rr.Body)
	}
	if obj, err := store.Get(t.Context(), "default", invalidName); err == nil {
		t.Fatalf("expected no object stored after rejected apply, got %#v", obj)
	}
}

// seedInvalidNamedObject persists an object with a rule-violating name
// directly into the store, bypassing the handlers, to model an object
// persisted before the name rule existed.
func seedInvalidNamedObject(t *testing.T, store *memory.MemoryStore) {
	t.Helper()
	existing := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": validatingObjectGVK.GroupVersion().String(),
		"kind":       validatingObjectGVK.Kind,
		"metadata": map[string]interface{}{
			"name":      invalidName,
			"namespace": "default",
		},
		"spec": map[string]interface{}{"field": "old-value"},
	}}
	if err := store.Create(context.Background(), existing); err != nil {
		t.Fatalf("failed to seed object with invalid name: %v", err)
	}
}
