package session

import (
	"slices"
	"strings"
)

func LabelValue(labels []string, key string) string {
	for _, l := range labels {
		if k, v, ok := strings.Cut(l, "="); ok && k == key {
			return v
		}
	}
	return ""
}

func HasLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
		if !strings.Contains(want, "=") {
			if k, _, ok := strings.Cut(l, "="); ok && k == want {
				return true
			}
		}
	}
	return false
}

func LabelKeys(sessions []Session) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range sessions {
		for _, l := range s.Labels {
			if k, _, ok := strings.Cut(l, "="); ok && k != "" && !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out
}

func EditLabels(labels []string, edit string) []string {
	edit = strings.TrimSpace(edit)
	if edit == "" {
		return slices.Clone(labels)
	}
	if rm := strings.TrimPrefix(edit, "-"); rm != edit {
		return dropLabel(labels, strings.TrimSpace(rm), true)
	}
	if k, v, ok := strings.Cut(edit, "="); ok {
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k == "" {
			return slices.Clone(labels)
		}
		labels = dropLabel(labels, k, false)
		if v == "" {
			return labels
		}
		return append(labels, k+"="+v)
	}
	for _, l := range labels {
		if l == edit {
			return slices.Clone(labels)
		}
	}
	return append(slices.Clone(labels), edit)
}

func dropLabel(labels []string, token string, bare bool) []string {
	return slices.DeleteFunc(slices.Clone(labels), func(label string) bool {
		key, _, pair := strings.Cut(label, "=")
		return pair && key == token || bare && label == token
	})
}
