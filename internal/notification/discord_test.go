package notification

import (
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

// A delivery error must not reveal the webhook URL, which contains its token.
func TestPostErrorHidesWebhook(t *testing.T) {
	d := NewDiscord(zerolog.Nop())
	const webhook = "http://127.0.0.1:1/api/webhooks/123/SECRET-TOKEN"
	err := withoutURL(func() error {
		_, err := d.client.Post(webhook, "application/json", strings.NewReader("{}"))
		return err
	}())
	if err == nil {
		t.Fatal("expected a connection error")
	}
	if strings.Contains(err.Error(), "SECRET-TOKEN") || strings.Contains(err.Error(), "webhooks") {
		t.Errorf("error leaks the webhook: %v", err)
	}
}
