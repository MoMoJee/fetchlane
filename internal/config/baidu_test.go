package config

import "testing"

func TestBaiduSelfShareRootRequiresExistingFetchLaneDirectory(t *testing.T) {
	const appRoot = "/apps/bdpan/FetchLane"
	for _, tt := range []struct {
		appRoot, root string
		want          bool
	}{
		{appRoot, appRoot, true},
		{"/apps/bdpan", appRoot, true},
		{baiduCLIInbox, appRoot, false},
		{appRoot, baiduCLIInbox, false},
		{appRoot, baiduCLIInbox + "/attempt", false},
		{appRoot, appRoot + "/originals", false},
		{appRoot, appRoot + "/", false},
		{appRoot, appRoot + "-foreign", false},
		{"/apps/bdpan", "/apps/bdpan", false},
	} {
		if got := validBaiduSelfShareRoot(tt.appRoot, tt.root); got != tt.want {
			t.Errorf("app root %s, self-share root %s: got %v, want %v", tt.appRoot, tt.root, got, tt.want)
		}
	}
}
