package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/leiyupeng/jumpserver-cli/internal/jmsd"
)

func TestMatchAssetExactAndCaseSensitive(t *testing.T) {
	assets := []jmsd.AssetRow{
		{ID: "1", Name: "ng0", Category: "host"},
		{ID: "2", Name: "NG0", Category: "host"},
		{ID: "3", Name: "ng0", Category: "database", Type: "mysql"},
	}
	got, _, err := matchAsset(assets, jmsd.ResourceEC2, "ng0")
	if err != nil {
		t.Fatalf("matchAsset() error = %v, want nil", err)
	}
	if got.ID != "1" {
		t.Errorf("matchAsset() = %+v, want the exact-case ec2 match (id=1)", got)
	}
}

func TestMatchAssetNotFound(t *testing.T) {
	assets := []jmsd.AssetRow{{ID: "1", Name: "ng0", Category: "host"}}
	_, _, err := matchAsset(assets, jmsd.ResourceEC2, "ng1")
	if !errors.Is(err, ErrAssetNotFound) {
		t.Errorf("matchAsset() error = %v, want ErrAssetNotFound", err)
	}
}

func TestMatchAssetAmbiguousAcrossOrgsOrNodes(t *testing.T) {
	// JumpServer allows the same name to recur across nodes/orgs -- this must
	// not silently pick one.
	assets := []jmsd.AssetRow{
		{ID: "1", Name: "ng0", Category: "host"},
		{ID: "2", Name: "ng0", Category: "host"},
	}
	_, matches, err := matchAsset(assets, jmsd.ResourceEC2, "ng0")
	if !errors.Is(err, ErrAssetAmbiguous) {
		t.Errorf("matchAsset() error = %v, want ErrAssetAmbiguous", err)
	}
	if len(matches) != 2 {
		t.Errorf("matchAsset() matches = %v, want both candidates for the caller to list", matches)
	}
}

func TestMatchAssetKindFiltersFirst(t *testing.T) {
	// Same name, different kind -- ":ec2 ng0" must not match a database
	// asset that happens to share the name.
	assets := []jmsd.AssetRow{
		{ID: "1", Name: "ng0", Category: "database", Type: "mysql"},
	}
	_, _, err := matchAsset(assets, jmsd.ResourceEC2, "ng0")
	if !errors.Is(err, ErrAssetNotFound) {
		t.Errorf("matchAsset() error = %v, want ErrAssetNotFound -- kind must be checked, not just name", err)
	}
}

func TestMatchAssetAllAdmitsEveryKind(t *testing.T) {
	assets := []jmsd.AssetRow{{ID: "1", Name: "ng0", Category: "cloud", Type: "k8s"}}
	got, _, err := matchAsset(assets, jmsd.ResourceAll, "ng0")
	if err != nil || got.ID != "1" {
		t.Errorf("matchAsset(ResourceAll, ...) = (%+v, %v), want the k8s asset matched", got, err)
	}
}

func TestMatchAccountByUsername(t *testing.T) {
	options := []jmsd.AccountOption{
		{Alias: "a1", Name: "Root Account", Username: "root"},
		{Alias: "a2", Name: "Ops", Username: "ops"},
	}
	got, err := matchAccountByUsername(options, "ops")
	if err != nil || got.Alias != "a2" {
		t.Errorf("matchAccountByUsername(ops) = (%+v, %v), want the ops account", got, err)
	}
}

func TestMatchAccountByUsernameNotFound(t *testing.T) {
	options := []jmsd.AccountOption{{Alias: "a1", Username: "root"}}
	_, err := matchAccountByUsername(options, "admin")
	if !errors.Is(err, ErrAccountNotFound) {
		t.Errorf("matchAccountByUsername() error = %v, want ErrAccountNotFound", err)
	}
}

func TestMatchAccountByUsernameAmbiguous(t *testing.T) {
	// A manually-added account and an auto-discovered one can share a
	// Username on the same asset -- must not be picked between.
	options := []jmsd.AccountOption{
		{Alias: "a1", Name: "manual", Username: "root"},
		{Alias: "a2", Name: "discovered", Username: "root"},
	}
	_, err := matchAccountByUsername(options, "root")
	if !errors.Is(err, ErrAccountAmbiguous) {
		t.Errorf("matchAccountByUsername() error = %v, want ErrAccountAmbiguous", err)
	}
}

func TestMatchAssetByIP(t *testing.T) {
	assets := []jmsd.AssetRow{
		{ID: "1", Name: "web-10.0.0.13", Address: "10.0.0.13", Category: "host", Type: "linux"},
		{ID: "2", Name: "other", Address: "10.0.0.14", Category: "host", Type: "linux"},
	}
	got, _, err := matchAsset(assets, jmsd.ResourceEC2, "10.0.0.13")
	if err != nil || got.ID != "1" {
		t.Fatalf("matchAsset by IP = %+v, %v; want asset 1", got, err)
	}
	if _, _, err := matchAsset(assets, jmsd.ResourceEC2, "10.0.0"); err == nil {
		t.Fatal("a partial IP matched")
	}
}

// A miss on an unregistered RDS reader endpoint, or on a partial name, has to
// point at the asset that exists -- and never at another kind's.
func TestSimilarAssetsOnMiss(t *testing.T) {
	assets := []jmsd.AssetRow{
		{ID: "1", Name: "aws-prod-eng-podcast-db", Address: "prod-eng-podcast.cluster-abc.us-east-1.rds.amazonaws.com", Category: "database", Type: "mysql"},
		{ID: "2", Name: "podcast-web", Address: "10.0.0.5", Category: "host"},
		{ID: "3", Name: "other-db", Address: "other.cluster-abc.us-east-1.rds.amazonaws.com", Category: "database", Type: "mysql"},
	}
	for _, name := range []string{"prod-eng-podcast.cluster-ro-abc.us-east-1.rds.amazonaws.com", "PODCAST", "prod-eng-podcast"} {
		got := similarAssets(assets, jmsd.ResourceRDS, name)
		if len(got) != 1 || got[0].ID != "1" {
			t.Errorf("similarAssets(rds, %q) = %v, want only the podcast database", name, got)
		}
	}
	if got := similarAssets(assets, jmsd.ResourceEC2, "10.0.0.9"); len(got) != 0 {
		t.Errorf("similarAssets(ec2, 10.0.0.9) = %v, want none: an IP's first octet is not a name", got)
	}

	redisAssets := []jmsd.AssetRow{
		{ID: "r1", Name: "prod-billing-10.210.1.20-redis", Address: "10.210.1.20", Category: "database", Type: "redis"},
		{ID: "r2", Name: "prod-ad-notice-new-v3-powermo-10.210.1.125-redis", Address: "10.210.1.125", Category: "database", Type: "redis"},
		{ID: "r3", Name: "prod-ad-other-10.210.1.30-redis", Address: "10.210.1.30", Category: "database", Type: "redis"},
	}
	gotRedis := similarAssets(redisAssets, jmsd.ResourceRedis, "prod-ad-notice-new-v3-powermo-master-br002-internal.redis.mobiusfire.com")
	if len(gotRedis) != 1 || gotRedis[0].ID != "r2" {
		t.Errorf("similarAssets(redis powermo) = %v, want only r2", gotRedis)
	}
	if gotGeneric := similarAssets(redisAssets, jmsd.ResourceRedis, "prod.internal.example.com"); len(gotGeneric) != 0 {
		t.Errorf("similarAssets(generic first label) = %v, want none", gotGeneric)
	}
}

func TestFallbackMatchAssetAuroraAndDNS(t *testing.T) {
	origLookup := lookupHostIPv4
	t.Cleanup(func() { lookupHostIPv4 = origLookup })
	lookupHostIPv4 = func(_ context.Context, host string) ([]string, error) {
		switch host {
		case "cache-unique.internal.example.com":
			return []string{"10.210.1.125"}, nil
		case "cache-name-trap.internal.example.com":
			return []string{"10.0.0.8"}, nil
		case "cache-multi.internal.example.com":
			return []string{"10.210.1.125", "10.210.1.126"}, nil
		default:
			return nil, errors.New("no such host")
		}
	}

	assets := []jmsd.AssetRow{
		{ID: "w1", Name: "podcast-writer", Address: "prod-podcast.cluster-abc.us-east-1.rds.amazonaws.com", Category: "database", Type: "mysql"},
		{ID: "w-trap", Name: "trap.cluster-xyz.us-east-1.rds.amazonaws.com", Address: "real-other.cluster-xyz.us-east-1.rds.amazonaws.com", Category: "database", Type: "mysql"},
		{ID: "r1", Name: "powermo-redis", Address: "10.210.1.125", Category: "database", Type: "redis"},
		{ID: "r-trap", Name: "10.0.0.8", Address: "10.0.0.99", Category: "database", Type: "redis"},
	}

	// Aurora reader -> writer: only on read-only query mode, Address-only
	if _, _, _, ok := fallbackMatchAsset(context.Background(), assets, jmsd.ResourceRDS, "prod-podcast.cluster-ro-abc.us-east-1.rds.amazonaws.com", false); ok {
		t.Fatal("Aurora fallback must not run for interactive connections")
	}
	gotW, noteW, isAurora, ok := fallbackMatchAsset(context.Background(), assets, jmsd.ResourceRDS, "prod-podcast.cluster-ro-abc.us-east-1.rds.amazonaws.com", true)
	if !ok || !isAurora || gotW.ID != "w1" || !strings.Contains(noteW, "writer") {
		t.Fatalf("Aurora fallback = (%+v, %q, %t, %t), want w1 with writer notice", gotW, noteW, isAurora, ok)
	}
	if _, _, _, ok := fallbackMatchAsset(context.Background(), assets, jmsd.ResourceRDS, "trap.cluster-ro-xyz.us-east-1.rds.amazonaws.com", true); ok {
		t.Fatal("Aurora fallback must match Address only, never Name")
	}

	// DNS unique IPv4 -> unique same-kind asset by Address only
	gotR, noteR, isAuroraR, ok := fallbackMatchAsset(context.Background(), assets, jmsd.ResourceRedis, "cache-unique.internal.example.com", true)
	if !ok || isAuroraR || gotR.ID != "r1" || !strings.Contains(noteR, "10.210.1.125") {
		t.Fatalf("DNS fallback = (%+v, %q, %t, %t), want r1 with IP notice", gotR, noteR, isAuroraR, ok)
	}
	if _, _, _, ok := fallbackMatchAsset(context.Background(), assets, jmsd.ResourceRedis, "cache-name-trap.internal.example.com", true); ok {
		t.Fatal("DNS fallback must match Address only, never Name")
	}
	if _, _, _, ok := fallbackMatchAsset(context.Background(), assets, jmsd.ResourceRedis, "cache-multi.internal.example.com", true); ok {
		t.Fatal("multi-IP DNS response must not auto-connect")
	}
}
