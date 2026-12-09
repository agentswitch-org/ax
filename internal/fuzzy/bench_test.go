package fuzzy

import (
	"fmt"
	"testing"
)

func BenchmarkRankSessions(b *testing.B) {
	for _, n := range []int{100, 500, 2000} {
		items := make([]string, n)
		for i := range items {
			items[i] = fmt.Sprintf("claude worker-%d /src/project-%d refactor the parser and add regression coverage session-%06d", i, i%50, i)
		}
		for _, query := range []string{"parser", "regression", "absent-query-xyz"} {
			b.Run(fmt.Sprintf("%d/%s", n, query), func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					Rank(query, items, 0, func(i int) string { return items[i] })
				}
			})
		}
	}
}
