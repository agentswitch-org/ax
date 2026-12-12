package search

import (
	"bufio"
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

type Searcher interface {
	Matches(query string, files []string, perFile int) map[string][]int
}

func New(cfg config.Config) Searcher {
	if _, err := exec.LookPath("rg"); err == nil {
		return ripgrep{}
	}
	return inproc{}
}

type inproc struct{}

func (inproc) Matches(query string, files []string, perFile int) map[string][]int {
	query = strings.TrimSpace(query)
	if query == "" || len(files) == 0 {
		return nil
	}
	q := strings.ToLower(query)
	res := map[string][]int{}
	for _, f := range files {
		file, err := os.Open(f)
		if err != nil {
			continue
		}
		hits := 0
		reader := bufio.NewReader(file)
		for i := 1; ; i++ {
			line, err := reader.ReadString('\n')
			if strings.Contains(strings.ToLower(line), q) {
				res[f] = append(res[f], i)
				if hits++; perFile > 0 && hits >= perFile {
					break
				}
			}
			if err != nil {
				break
			}
		}
		file.Close()
	}
	return res
}

type ripgrep struct{}

const (
	rgMaxFilesPerBatch = 128
	rgMaxBytesPerBatch = 16 << 10
)

func (ripgrep) Matches(query string, files []string, perFile int) map[string][]int {
	query = strings.TrimSpace(query)
	if query == "" || len(files) == 0 {
		return nil
	}
	base := []string{"--no-config", "--color=never", "--text", "-n", "-H", "-i", "-F", "--null"}
	if perFile > 0 {
		base = append(base, "-m", strconv.Itoa(perFile))
	}
	base = append(base, "--", query)

	res := map[string][]int{}
	for start := 0; start < len(files); {
		end := start
		bytes := 0
		for end < len(files) && end-start < rgMaxFilesPerBatch {
			add := len(files[end]) + 1
			if end > start && bytes+add > rgMaxBytesPerBatch {
				break
			}
			bytes += add
			end++
		}
		batch := files[start:end]
		start = end

		args := make([]string, 0, len(base)+len(batch))
		args = append(args, base...)
		args = append(args, batch...)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		out, err := exec.CommandContext(ctx, "rg", args...).Output()
		cancel()
		if err != nil {
			var ee *exec.ExitError
			// rg exits 1 when no matches are found, and 2 on bad args/unreadable
			// files (while still printing matches from readable files). Fall back
			// to in-process search only when rg itself fails to execute or exits >2.
			if !errors.As(err, &ee) || (ee.ExitCode() != 1 && !(ee.ExitCode() == 2 && len(out) > 0)) {
				maps.Copy(res, inproc{}.Matches(query, batch, perFile))
				continue
			}
		}
		rest := string(out)
		for rest != "" {
			path, body, ok := strings.Cut(rest, "\x00")
			if !ok {
				break
			}
			record, tail, _ := strings.Cut(body, "\n")
			rest = tail
			if file, line, ok := splitMatch(path + "\x00" + record); ok {
				res[file] = append(res[file], line)
			}
		}
	}
	return res
}

func splitMatch(m string) (file string, line int, ok bool) {
	file, body, found := strings.Cut(m, "\x00")
	if !found {
		file, body, found = strings.Cut(m, ":")
	}
	number, _, numbered := strings.Cut(body, ":")
	line, err := strconv.Atoi(number)
	if !found || !numbered || err != nil {
		return "", 0, false
	}
	return file, line, true
}
