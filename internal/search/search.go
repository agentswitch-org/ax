package search

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"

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

func (ripgrep) Matches(query string, files []string, perFile int) map[string][]int {
	query = strings.TrimSpace(query)
	if query == "" || len(files) == 0 {
		return nil
	}
	args := []string{"-n", "-H", "-i", "-F", "--null"}
	if perFile > 0 {
		args = append(args, "-m", strconv.Itoa(perFile))
	}
	args = append(args, "--", query)
	args = append(args, files...)
	out, _ := exec.Command("rg", args...).Output()
	res := map[string][]int{}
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
