package state

import "testing"

func TestIsYolo(t *testing.T) {
	yes := []string{
		`omp --session-id abc --extension 'a b' --offline --approval-mode=yolo`,
		`/bin/omp --resume 'my saved file' --thinking high --approval-mode yolo`,
		`omp --model=vendor/model --auto-approve`,
		"'sh' '-c' 'exec grok --always-approve'",
		"'codex' '--sandbox=danger-full-access'",
		"& 'claude' '--permission-mode' 'bypassPermissions'",
		"claude --session-id 'x' --dangerously-skip-permissions 'do the task'",
		"codex --yolo 'task'",
		"codex --dangerously-bypass-approvals-and-sandbox",
		"codex exec --skip-git-repo-check --sandbox danger-full-access -c approval_policy=\"never\" 'task'",
		"claude --permission-mode bypassPermissions",

		`claude --append-system-prompt 'You'\''re the orchestrator' --dangerously-skip-permissions 'task'`,
		"claude '--yolo'",
		`claude "--dangerously-skip-permissions"`,
		"agy --conversation abc --dangerously-skip-permissions",
		"agy --conversation abc --dangerously-skip-permissions=true",
		"opencode --session ses_1 --auto",
		"'/Users/test/.opencode/bin/opencode' '--session' 'ses_1' '--standalone' '--auto=true'",
	}
	no := []string{
		`pi --approval-mode=yolo`,
		`claude --auto-approve`,
		`omp --auto-approve --approval-mode always-ask`,
		`omp --approval-mode=yolo --approval-mode=write`,
		`omp --approval-mode=always-ask-cached`,
		`omp --system-prompt '--approval-mode=yolo'`,
		`omp --append-system-prompt '--auto-approve'`,
		`omp -- --approval-mode yolo`,
		`omp 'explain' --auto-approve`,
		`omp --unknown --auto-approve`,
		`omp --plan-yolo`,
		"codex --full-auto", // the sandboxed preset is not YOLO
		"opencode --session ses_1 --auto=false",
		"claude --auto",
		"agy --conversation abc --dangerously-skip-permissions=false",
		"codex -- --yolo",
		"codex --yolo-extra",
		"codex --model=--yolo",
		"claude 'bypassPermissions'",
		"codex 'danger-full-access'",
		"claude --session-id 'x' 'document the --dangerously-skip-permissions flag'",
		"pi --session 'y'",
		"claude 'is --yolo safe?'",
		`claude "is --yolo safe?"`,
		`claude "document the --dangerously-skip-permissions flag"`,
		"check_mode && exec claude --dangerously-skip-permissions; claude --resume sess-a",
		"check_mode && exec claude --dangerously-skip-permissions",
		"false || claude --dangerously-skip-permissions",
		"claude --dangerously-skip-permissions || claude --resume sess-a",
		"claude --dangerously-skip-permissions; claude --resume sess-a",
		"if false; then claude --dangerously-skip-permissions; fi; claude --resume sess-a",
		`sep=--; exec claude "$sep" --dangerously-skip-permissions`,
		`flag=--system-prompt; exec claude "$flag" --dangerously-skip-permissions`,
		`claude --system-prompt '--dangerously-skip-permissions'`,
		`claude --append-system-prompt '--yolo'`,
		`claude --unknown-flag '--dangerously-skip-permissions'`,
		`codex --sandbox '--yolo'`,
		`claude --permission-mode '--dangerously-skip-permissions'`,
		`claude -c -- --dangerously-skip-permissions`,
		`claude -p -- --dangerously-skip-permissions`,
		`claude --resume -- --dangerously-skip-permissions`,
		`codex -c -- --yolo`,
	}
	for _, c := range yes {
		if !IsYolo(c) {
			t.Fatalf("IsYolo(%q) = false", c)
		}
	}
	for _, c := range no {
		if IsYolo(c) {
			t.Fatalf("IsYolo(%q) = true", c)
		}
	}
}
