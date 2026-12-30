package watchdog

import "testing"

func TestOnFailRequiredDomain(t *testing.T) {
	tests := []struct {
		onFail        string
		wantDomain    string
		wantExtra     bool
		wantKnown     bool
	}{
		{onFail: "", wantDomain: "", wantExtra: false, wantKnown: true},
		{onFail: "notify", wantDomain: "", wantExtra: false, wantKnown: true},
		{onFail: "webhook:https://example.com/hook", wantDomain: "", wantExtra: false, wantKnown: true},
		{onFail: "restart_container:plex", wantDomain: "docker", wantExtra: true, wantKnown: true},
		{onFail: "restart_vm:win11", wantDomain: "", wantExtra: true, wantKnown: false},
		{onFail: "exec:/bin/sh", wantDomain: "", wantExtra: true, wantKnown: false},
	}

	for _, tc := range tests {
		t.Run(tc.onFail, func(t *testing.T) {
			dom, reqExtra, known := OnFailRequiredDomain(tc.onFail)
			if dom != tc.wantDomain || reqExtra != tc.wantExtra || known != tc.wantKnown {
				t.Errorf("OnFailRequiredDomain(%q) = (%q, %v, %v), want (%q, %v, %v)",
					tc.onFail, dom, reqExtra, known, tc.wantDomain, tc.wantExtra, tc.wantKnown)
			}
		})
	}
}
