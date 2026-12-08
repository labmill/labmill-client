package launch

import "testing"

func TestAutoDownloadBytes(t *testing.T) {
	const gib = int64(1) << 30
	for _, c := range []struct {
		user, site float64
		want       int64
	}{{0, 0, 0}, {0, 20, 20 * gib}, {2, 20, 2 * gib}} {
		if got := autoDownloadBytes(c.user, c.site); got != c.want {
			t.Errorf("(%v, %v) = %d, want %d", c.user, c.site, got, c.want)
		}
	}
}
