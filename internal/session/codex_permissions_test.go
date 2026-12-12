package session

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCodexRecordedPermissionMode(t *testing.T) {
	f := filepath.Join(t.TempDir(), "fixture.jsonl")
	records := `{"type":"session_meta","payload":{"id":"selected"}}
{"timestamp":"2026-12-10T10:01:00Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":"selected","thread_settings":{"approval_policy":"never","active_permission_profile":{"id":":danger-full-access"}}}}
{"timestamp":"2026-12-10T10:02:00Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":"other","thread_settings":{"approval_policy":"on-request","active_permission_profile":{"id":":workspace"}}}}
{"timestamp":"2026-12-10T09:00:00Z","type":"turn_context","payload":{"approval_policy":"on-request","sandbox_policy":{"type":"workspace-write"}}}
`
	for _, tc := range []struct {
		extra string
		want  bool
	}{{"", true}, {`{"timestamp":"2026-12-10T10:04:00Z","type":"event_msg","payload":{"type":"thread_settings_applied","thread_settings":{"approval_policy":"on-request","active_permission_profile":{"id":":workspace"}}}}`, false}} {
		if err := os.WriteFile(f, []byte(records+tc.extra), 0600); err != nil {
			t.Fatal(err)
		}
		s := parseCodex(f)
		if s.Bypass != tc.want || s.BypassAt.IsZero() {
			t.Fatal(s.Bypass, s.BypassAt)
		}
	}
}
