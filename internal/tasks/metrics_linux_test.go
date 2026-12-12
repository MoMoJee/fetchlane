package tasks

import "testing"

func TestE14LoadavgCountsTotalSchedulingEntities(t *testing.T) {
	count, ok := loadavgThreadCount("0.23 0.40 0.50 3/876 9210\n")
	if !ok || count != 876 {
		t.Fatal(count, ok)
	}
	for _, bad := range []string{"", "0 0 0 3 1", "0 0 0 3/ 1", "0 0 0 3/-1 1", "0 0 0 x/5 1", "0 0 0 1/2/3 1"} {
		if count, ok := loadavgThreadCount(bad); ok {
			t.Errorf("accepted %q as %d", bad, count)
		}
	}
}
