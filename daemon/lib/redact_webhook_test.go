package lib

import (
	"strings"
	"testing"
)

// A failed notification logs Go's url.Error, which quotes the full request
// URL. These services carry the credential in the URL path.
func TestRedactHidesWebhookTokensInSendErrors(t *testing.T) {
	tests := map[string]struct{ in, secret string }{
		"discord":  {`Post "https://discord.com/api/webhooks/1234567890/abcDEF-tok_en": dial tcp: i/o timeout`, "abcDEF-tok_en"},
		"telegram": {`Post "https://api.telegram.org/bot123456:ABC-secret/sendMessage": EOF`, "ABC-secret"},
		"slack":    {`Post "https://hooks.slack.com/services/T000/B000/XXXXsecret": EOF`, "XXXXsecret"},
		"teams":    {`Post "https://x.webhook.office.com/webhookb2/guid-secret/IncomingWebhook/abc": EOF`, "guid-secret"},
		"port":     {`Post "https://hooks.slack.com:443/services/T000/B000/PORTsecret": EOF`, "PORTsecret"},
		"workflow": {`Post "https://prod-1.westus.logic.azure.com:443/workflows/abc/triggers/manual/paths/invoke?api-version=2016-06-01&sig=SIGsecret": EOF`, "SIGsecret"},
		"two keys": {`Get "https://example.com/push?key=first&token=SECONDsecret": EOF`, "SECONDsecret"},
	}
	for name, tc := range tests {
		if got := Redact(tc.in); strings.Contains(got, tc.secret) {
			t.Errorf("%s: Redact left the credential in %q", name, got)
		}
	}
}
