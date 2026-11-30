package state

import (
	"fmt"
	"testing"
	"time"
)

// History is read from disk on every request. Track its cost at a size a busy
// homelab reaches within the default 14 day retention.
func BenchmarkListDeployments(b *testing.B) {
	for _, records := range []int{500, 2000} {
		b.Run(fmt.Sprintf("%d_records", records), func(b *testing.B) {
			store := NewFileStore(b.TempDir())
			if err := store.Init(); err != nil {
				b.Fatal(err)
			}
			base := time.Now().UTC()
			for i := range records {
				deployment := newTestDeployment(fmt.Sprintf("p%d", i%20), "h1")
				deployment.StartedAt = base.Add(time.Duration(i) * time.Second)
				if err := store.SaveDeployment(deployment); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for b.Loop() {
				if _, err := store.ListDeployments("", "", 50); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
