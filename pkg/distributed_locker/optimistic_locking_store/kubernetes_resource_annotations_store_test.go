package optimistic_locking_store

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

// The context of the caller reaches the Kubernetes client. The client is a real
// one: client-go/dynamic/fake ignores contexts.
func TestKubernetesResourceAnnotationsStore_PassesContext(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": "cm"}}`)
	}))
	defer server.Close()
	client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	for _, namespace := range []string{"", "ns"} {
		t.Run(fmt.Sprintf("namespace %q", namespace), func(t *testing.T) {
			store := NewKubernetesResourceAnnotationsStore(client, schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, "cm", namespace)
			value, err := store.GetValue(t.Context(), "key")
			if err != nil {
				t.Fatalf("get: %v", err)
			}

			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if _, err := store.GetValue(ctx, "key"); !errors.Is(err, context.Canceled) {
				t.Errorf("get: %v; want %v", err, context.Canceled)
			}
			if err := store.PutValue(ctx, "key", value); !errors.Is(err, context.Canceled) {
				t.Errorf("put: %v; want %v", err, context.Canceled)
			}
		})
	}
}
