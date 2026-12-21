package clipboard

import (
	"context"
	"encoding/base64"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// Copy tries the platform clipboard first. Keep OSC 52 off CLI stdout so
// callers can always parse the ID or JSON independently of the clipboard.
func Copy(text string, terminal io.Writer) error {
	commands := [][]string{{"wl-copy"}, {"xclip", "-selection", "clipboard"}, {"xsel", "--clipboard", "--input"}}
	switch runtime.GOOS {
	case "darwin":
		commands = [][]string{{"pbcopy"}}
	case "windows":
		commands = [][]string{{"clip.exe"}, {"clip"}}
	}
	for _, argv := range commands {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		c := exec.CommandContext(ctx, argv[0], argv[1:]...)
		c.Stdin = strings.NewReader(text)
		err := c.Run()
		cancel()
		if err == nil {
			return nil
		}
	}
	_, err := io.WriteString(terminal, "\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(text))+"\x07")
	return err
}
