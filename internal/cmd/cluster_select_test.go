package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brimblehq/anarchy/internal/auth"
	"github.com/brimblehq/anarchy/internal/client"
)

const (
	shopID   = "0123456789abcdef01234567"
	firstID  = "aaaaaaaaaaaaaaaaaaaaaaaa"
	secondID = "bbbbbbbbbbbbbbbbbbbbbbbb"
	goneID   = "cccccccccccccccccccccccc"
)

func serveClusters(t *testing.T) *int {
	t.Helper()
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v1/clusters" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		// Two pages, to prove that every cluster is read.
		items := fmt.Sprintf(`{"id":%q,"name":"shop","status":"ready"},{"id":%q,"name":"twin","status":"ready"}`, shopID, firstID)
		if r.URL.Query().Get("page") == "2" {
			items = fmt.Sprintf(`{"id":%q,"name":"twin","status":"failed"},{"id":%q,"name":"gone","status":"deleted"}`, secondID, goneID)
		}
		fmt.Fprintf(w, `{"message":"Clusters fetched","data":{"items":[%s],"total":4}}`, items)
	}))
	previous := coreClient
	coreClient = client.NewCore(server.URL, 5*time.Second, auth.Credentials{APIKey: "key"}, "test")
	t.Cleanup(func() { coreClient = previous; server.Close() })
	return &calls
}

func TestPickClusterFindsAClusterByName(t *testing.T) {
	serveClusters(t)
	for _, name := range []string{"shop", "Shop"} {
		if id, err := pickCluster(context.Background(), name); err != nil || id != shopID {
			t.Errorf("%q: got %q, %v", name, id, err)
		}
	}
}

func TestPickClusterUsesAnIDWithoutListing(t *testing.T) {
	calls := serveClusters(t)
	if id, err := pickCluster(context.Background(), goneID); err != nil || id != goneID || *calls != 0 {
		t.Errorf("got %q, %v after %d calls", id, err, *calls)
	}
}

func TestPickClusterExplainsWhatIsWrong(t *testing.T) {
	serveClusters(t)
	for arg, want := range map[string]string{
		"missing": "not found",
		"gone":    "not found", // deleted clusters don't count
		"twin":    firstID + ", " + secondID,
		"":        "pass its name",
	} {
		if _, err := pickCluster(context.Background(), arg); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want an error with %q, got %v", arg, want, err)
		}
	}
}

func TestClusterLabelShowsTheIDOnlyForSharedNames(t *testing.T) {
	clusters := []client.Cluster{{ID: shopID, Name: "shop"}, {ID: firstID, Name: "twin"}, {ID: secondID, Name: "twin"}}
	if label := clusterLabel(clusters[0], clusters); strings.Contains(label, shopID) {
		t.Errorf("a unique name needs no ID: %q", label)
	}
	if label := clusterLabel(clusters[1], clusters); !strings.Contains(label, firstID) {
		t.Errorf("a shared name needs the ID: %q", label)
	}
}

func TestSplitKubectlArgs(t *testing.T) {
	for _, test := range []struct {
		args    []string
		dash    int
		cluster string
		rest    []string
	}{
		{[]string{"shop", "get", "pods"}, 1, "shop", []string{"get", "pods"}},
		{[]string{"shop", "get", "pods"}, -1, "shop", []string{"get", "pods"}},
		{[]string{"get", "pods"}, 0, "", []string{"get", "pods"}},
	} {
		if cluster, rest := splitKubectlArgs(test.args, test.dash); cluster != test.cluster || !slices.Equal(rest, test.rest) {
			t.Errorf("%v at %d: got %q %v", test.args, test.dash, cluster, rest)
		}
	}
}
