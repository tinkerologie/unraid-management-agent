package dto

import (
	"encoding/json"
	"testing"
)

func TestUPSConfigUpdateRequest_NullableIntTriState(t *testing.T) {
	t.Run("omitted leaves Set false", func(t *testing.T) {
		var req UPSConfigUpdateRequest
		if err := json.Unmarshal([]byte(`{"battery_level":20}`), &req); err != nil {
			t.Fatalf("unexpected unmarshal error: %v", err)
		}
		if req.OverrideUPSCapacity.Set {
			t.Errorf("OverrideUPSCapacity.Set = true, want false")
		}
		if req.OverrideUPSCapacity.Value != nil {
			t.Errorf("OverrideUPSCapacity.Value = %v, want nil", req.OverrideUPSCapacity.Value)
		}
		if !req.HasUpdates() {
			t.Errorf("HasUpdates() = false, want true")
		}
	})

	t.Run("explicit null sets Set true and Value nil", func(t *testing.T) {
		var req UPSConfigUpdateRequest
		if err := json.Unmarshal([]byte(`{"override_ups_capacity":null}`), &req); err != nil {
			t.Fatalf("unexpected unmarshal error: %v", err)
		}
		if !req.OverrideUPSCapacity.Set {
			t.Errorf("OverrideUPSCapacity.Set = false, want true")
		}
		if req.OverrideUPSCapacity.Value != nil {
			t.Errorf("OverrideUPSCapacity.Value = %v, want nil", req.OverrideUPSCapacity.Value)
		}
		if !req.HasUpdates() {
			t.Errorf("HasUpdates() = false, want true for explicit null")
		}
	})

	t.Run("explicit zero sets Set true and Value 0", func(t *testing.T) {
		var req UPSConfigUpdateRequest
		if err := json.Unmarshal([]byte(`{"override_ups_capacity":0}`), &req); err != nil {
			t.Fatalf("unexpected unmarshal error: %v", err)
		}
		if !req.OverrideUPSCapacity.Set || req.OverrideUPSCapacity.Value == nil || *req.OverrideUPSCapacity.Value != 0 {
			t.Errorf("got Set=%v Value=%v, want Set=true Value=0", req.OverrideUPSCapacity.Set, req.OverrideUPSCapacity.Value)
		}
	})

	t.Run("explicit positive integer sets Set true and Value", func(t *testing.T) {
		var req UPSConfigUpdateRequest
		if err := json.Unmarshal([]byte(`{"override_ups_capacity":1500}`), &req); err != nil {
			t.Fatalf("unexpected unmarshal error: %v", err)
		}
		if !req.OverrideUPSCapacity.Set || req.OverrideUPSCapacity.Value == nil || *req.OverrideUPSCapacity.Value != 1500 {
			t.Errorf("got Set=%v Value=%v, want Set=true Value=1500", req.OverrideUPSCapacity.Set, req.OverrideUPSCapacity.Value)
		}
	})

	t.Run("empty object reports HasUpdates false", func(t *testing.T) {
		var req UPSConfigUpdateRequest
		if err := json.Unmarshal([]byte(`{}`), &req); err != nil {
			t.Fatalf("unexpected unmarshal error: %v", err)
		}
		if req.HasUpdates() {
			t.Errorf("HasUpdates() = true for empty object, want false")
		}
	})

	invalidPayloads := []struct {
		name string
		body string
	}{
		{name: "float", body: `{"override_ups_capacity":12.5}`},
		{name: "float zero decimal", body: `{"override_ups_capacity":12.0}`},
		{name: "string", body: `{"override_ups_capacity":"1000"}`},
		{name: "boolean", body: `{"override_ups_capacity":true}`},
		{name: "object", body: `{"override_ups_capacity":{}}`},
		{name: "array", body: `{"override_ups_capacity":[]}`},
	}

	for _, tc := range invalidPayloads {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			var req UPSConfigUpdateRequest
			if err := json.Unmarshal([]byte(tc.body), &req); err == nil {
				t.Errorf("expected unmarshal error for %s (%s), got nil", tc.name, tc.body)
			}
		})
	}
}
