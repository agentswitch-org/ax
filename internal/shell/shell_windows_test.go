//go:build windows

package shell

import (
	"slices"
	"testing"
)

func TestSplitWindowsCommandLine(t *testing.T) {
	for _, tc := range []struct {
		source string
		want   []string
	}{
		{`"C:\tool bin\ssh.exe" -i "C:\key store\fixture" box`, []string{`C:\tool bin\ssh.exe`, "-i", `C:\key store\fixture`, "box"}},
		{`ssh.exe "" "literal ; $(do-not-run) 界"`, []string{"ssh.exe", "", "literal ; $(do-not-run) 界"}},
		{`ssh.exe "trailing\\" "escaped\"quote" box`, []string{"ssh.exe", `trailing\`, `escaped"quote`, "box"}},
	} {
		got, err := Split(tc.source)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Fatalf("Split(%q) = %q, %v; want %q", tc.source, got, err, tc.want)
		}
	}
}
