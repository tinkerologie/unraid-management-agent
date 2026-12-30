package alerting

import "testing"

func TestActionChannelRequiredDomain(t *testing.T) {
	tests := []struct {
		channel      string
		wantDomain   string
		wantIsAction bool
		wantKnown    bool
	}{
		{channel: "unraid", wantDomain: "", wantIsAction: false, wantKnown: true},
		{channel: "ntfy://ntfy.sh/alerts", wantDomain: "", wantIsAction: false, wantKnown: true},
		{channel: "generic+https://example.com/hook", wantDomain: "", wantIsAction: false, wantKnown: true},
		{channel: "action://restart_container/plex", wantDomain: "docker", wantIsAction: true, wantKnown: true},
		{channel: "action://stop_container/plex", wantDomain: "docker", wantIsAction: true, wantKnown: true},
		{channel: "action://start_container/plex", wantDomain: "docker", wantIsAction: true, wantKnown: true},
		{channel: "action://restart_vm/win11", wantDomain: "vm", wantIsAction: true, wantKnown: true},
		{channel: "action://stop_vm/win11", wantDomain: "vm", wantIsAction: true, wantKnown: true},
		{channel: "action://start_vm/win11", wantDomain: "vm", wantIsAction: true, wantKnown: true},
		{channel: "action://force_stop_vm/win11", wantDomain: "vm", wantIsAction: true, wantKnown: true},
		{channel: "action://unknown_action/target", wantDomain: "", wantIsAction: true, wantKnown: false},
		{channel: "action://", wantDomain: "", wantIsAction: true, wantKnown: false},
	}

	for _, tc := range tests {
		t.Run(tc.channel, func(t *testing.T) {
			dom, isAction, known := ActionChannelRequiredDomain(tc.channel)
			if dom != tc.wantDomain || isAction != tc.wantIsAction || known != tc.wantKnown {
				t.Errorf("ActionChannelRequiredDomain(%q) = (%q, %v, %v), want (%q, %v, %v)",
					tc.channel, dom, isAction, known, tc.wantDomain, tc.wantIsAction, tc.wantKnown)
			}
		})
	}
}
