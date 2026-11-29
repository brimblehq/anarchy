package client

import "testing"

func TestConfigAnchorBasePath(t *testing.T) {
	cases := []struct {
		name   string
		anchor ConfigAnchor
		want   string
	}{
		{"project", ConfigAnchor{ProjectID: "64a3ea8e738718ac2531a00a"}, "/v1/config/64a3ea8e738718ac2531a00a"},
		{"environment", ConfigAnchor{EnvironmentID: "64a3ea8e738718ac2531a00b"}, "/v1/config/environments/64a3ea8e738718ac2531a00b"},
		{"environment wins when both are set", ConfigAnchor{ProjectID: "p", EnvironmentID: "e"}, "/v1/config/environments/e"},
		{"ids are escaped", ConfigAnchor{EnvironmentID: "a/b"}, "/v1/config/environments/a%2Fb"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.anchor.basePath(); got != tc.want {
				t.Fatalf("basePath() = %q, want %q", got, tc.want)
			}
		})
	}
}
