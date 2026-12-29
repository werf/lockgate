package optimistic_locking_store

import "testing"

// Callers change the returned value before PutValue; the stored record must
// not change with it, or concurrent readers see uncommitted data.
func TestInMemoryStore_GetValueReturnsCopy(t *testing.T) {
	store := NewInMemoryStore()

	for _, name := range []string{"new record", "existing record"} {
		value, err := store.GetValue(t.Context(), "key")
		if err != nil {
			t.Fatalf("%s: get: %v", name, err)
		}
		value.Data = "uncommitted"

		stored, err := store.GetValue(t.Context(), "key")
		if err != nil {
			t.Fatalf("%s: get: %v", name, err)
		}
		if stored.Data != "" {
			t.Fatalf("%s: stored data %q changed without PutValue", name, stored.Data)
		}
	}
}
