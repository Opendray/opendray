package channel

import (
	"context"
	"strings"
	"testing"

	"github.com/opendray/opendray-v2/internal/eventbus"
)

func TestSkipForOrigin_AttentionReachesOperator(t *testing.T) {
	cases := []struct {
		topic, origin string
		want          bool
	}{
		{"session.idle", "integration", true},
		{"session.ended", "integration", true},
		{"session.attention", "integration", false},
		{"session.attention", "operator", false},
		{"session.idle", "operator", false},
	}
	for _, tc := range cases {
		ev := eventbus.Event{Topic: tc.topic, Data: map[string]any{"origin": tc.origin}}
		if got := skipForOrigin(ev); got != tc.want {
			t.Errorf("skipForOrigin(%s, %s) = %v, want %v", tc.topic, tc.origin, got, tc.want)
		}
	}
}

// An idle event flagged needs_attention is dropped: the session.attention
// card that follows carries the prompt. The return happens before any
// store access, so a nil-store test hub is enough.
func TestDispatch_IdleWithAttentionIsSkipped(t *testing.T) {
	h := newTestHub(t)
	fc := &fakeChannel{id: "ch_test", kind: "telegram"}
	h.channels[fc.id] = fc

	h.dispatch(context.Background(), eventbus.Event{
		Topic: "session.idle",
		Data: map[string]any{
			"session_id":      "ses_x",
			"origin":          "operator",
			"needs_attention": true,
		},
	})
	if got := len(fc.sentTexts()); got != 0 {
		t.Fatalf("idle card must be suppressed when an attention card follows, got %d sends", got)
	}
}

func TestBuildNotificationCard_Attention(t *testing.T) {
	ev := eventbus.Event{
		Topic: "session.attention",
		Data: map[string]any{
			"session_id": "ses_abc",
			"prompt":     "Do you want to proceed?\n❯ 1. Yes\n  2. No",
		},
	}
	card := buildNotificationCard(ev, snippetPrefs{Include: true})
	if card == nil || card.Header == nil || card.Header.Title != "Approval needed" {
		t.Fatalf("unexpected card header: %+v", card)
	}
	text := card.RenderText()
	for _, want := range []string{"ses_abc", "waiting for a permission decision", "Do you want to proceed?"} {
		if !strings.Contains(text, want) {
			t.Errorf("card text missing %q:\n%s", want, text)
		}
	}
	// Snippet off: the prompt body is omitted.
	if text := buildNotificationCard(ev, snippetPrefs{Include: false}).RenderText(); strings.Contains(text, "Do you want") {
		t.Errorf("prompt shown with snippets disabled:\n%s", text)
	}
}
