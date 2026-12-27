package gate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// manifestFile writes doc to a file of its own and returns it as the one
// file runKubeconform is given.
func manifestFile(t *testing.T, doc string) []string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "0000.yaml")
	if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{p}
}

const poolManifest = `apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata:
  name: default
  namespace: metallb-system
spec:
  addresses: [10.0.4.200/29]
`

// schemaServer answers every schema request with status and counts them.
func schemaServer(t *testing.T, status int) (location string, hits *atomic.Int64) {
	t.Helper()
	hits = &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/{{.Group}}/{{.ResourceKind}}_{{.ResourceAPIVersion}}.json", hits
}

// A schema location that answers with a rate limit used to put every
// manifest of that kind into Blockers.Schema -- "manifests the target
// schemas reject" -- and so blocked every open pull request on apps none of
// them touched (gitops_homelab_2_0 #924, #926, #927, #1058, December 2026).
// Nothing rejected those manifests; nothing checked them. That is reported,
// and it does not block.
func TestASchemaThatCannotBeDownloadedIsNotARejection(t *testing.T) {
	needKubeconform(t)
	shortenKubeconform(t)
	loc, _ := schemaServer(t, http.StatusTooManyRequests)
	root := repoWith(t, map[string]string{"apps/pool.yaml": poolManifest})
	cfg := &Config{
		Sources: []Source{{Name: "apps", Type: SourceManifests, Paths: []string{"apps/*.yaml"}}},
		Validate: ValidateConfig{
			Enabled: true, IgnoreMissingSchemas: true, SchemaLocations: []string{loc},
		},
	}
	kubeconformAttemptTimeout = toolTimeout

	var out strings.Builder
	failures, unavailable, err := ValidateManifests(context.Background(), root, cfg, &Inventory{}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 0 {
		t.Fatalf("an unfetchable schema is not a rejection, got %+v\n%s", failures, out.String())
	}
	if len(unavailable) != 1 || unavailable[0].Kind != "IPAddressPool" || unavailable[0].Source != "apps" {
		t.Fatalf("want the one unchecked manifest named, got %+v", unavailable)
	}
	body := out.String()
	if !strings.Contains(body, "Not validated, because the schema could not be downloaded") || !strings.Contains(body, "apps (1)") {
		t.Errorf("an unchecked manifest must never be silent:\n%s", body)
	}
	if strings.Contains(body, "All rendered manifests passed") {
		t.Errorf("a run that checked nothing must not claim everything passed:\n%s", body)
	}
}

// A 404 is still "no schema here", which -ignore-missing-schemas skips; it
// must not be mistaken for an outage.
func TestAMissingSchemaIsNeitherRejectedNorUnavailable(t *testing.T) {
	needKubeconform(t)
	loc, _ := schemaServer(t, http.StatusNotFound)
	root := repoWith(t, map[string]string{"apps/pool.yaml": poolManifest})
	cfg := &Config{
		Sources: []Source{{Name: "apps", Type: SourceManifests, Paths: []string{"apps/*.yaml"}}},
		Validate: ValidateConfig{
			Enabled: true, IgnoreMissingSchemas: true, SchemaLocations: []string{loc},
		},
	}
	var out strings.Builder
	failures, unavailable, err := ValidateManifests(context.Background(), root, cfg, &Inventory{}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 0 || len(unavailable) != 0 {
		t.Fatalf("a 404 is a missing schema, got failures=%+v unavailable=%+v", failures, unavailable)
	}
}

// Every source is validated by one process, so a kind that appears in many
// sources is asked for once. One process per source asked once per source:
// kubeconform remembers a 404 only in memory, and on a live repository that
// was a request per CRD kind per source on every pull request.
func TestOneProcessAsksForEachSchemaOnce(t *testing.T) {
	needKubeconform(t)
	loc, hits := schemaServer(t, http.StatusNotFound)
	files := map[string]string{}
	var sources []Source
	for _, n := range []string{"a", "b", "c", "d"} {
		files[n+"/pool.yaml"] = poolManifest
		sources = append(sources, Source{Name: n, Type: SourceManifests, Paths: []string{n + "/*.yaml"}})
	}
	cfg := &Config{
		Sources: sources,
		Validate: ValidateConfig{
			Enabled: true, IgnoreMissingSchemas: true, SchemaLocations: []string{loc},
		},
	}
	var out strings.Builder
	if _, _, err := ValidateManifests(context.Background(), repoWith(t, files), cfg, &Inventory{}, &out); err != nil {
		t.Fatal(err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("four sources of one kind must cost one schema request, got %d", n)
	}
}

// One process, but each rejection still lands under the source it came
// from: the report and the structured failure both name it.
func TestARejectionIsAttributedToItsOwnSource(t *testing.T) {
	needKubeconform(t)
	root := repoWith(t, map[string]string{
		"good/cm.yaml": goodManifest,
		"bad/dep.yaml": badManifest,
		"also/cm.yaml": goodManifest,
	})
	cfg := &Config{
		Sources: []Source{
			{Name: "good", Type: SourceManifests, Paths: []string{"good/*.yaml"}},
			{Name: "bad", Type: SourceManifests, Paths: []string{"bad/*.yaml"}},
			{Name: "also", Type: SourceManifests, Paths: []string{"also/*.yaml"}},
		},
		Validate: ValidateConfig{Enabled: true, IgnoreMissingSchemas: true},
	}
	var out strings.Builder
	failures, _, err := ValidateManifests(context.Background(), root, cfg, &Inventory{}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 1 || failures[0].Source != "bad" || failures[0].Name != "broken" {
		t.Fatalf("want one failure from source bad, got %+v\n%s", failures, out.String())
	}
	if !strings.Contains(out.String(), "### bad\n") || strings.Contains(out.String(), "### good") {
		t.Errorf("the report must head the rejection with its own source:\n%s", out.String())
	}
}

func TestSchemaUnavailableReadsKubeconformsOwnWords(t *testing.T) {
	for msg, want := range map[string]bool{
		`failed downloading schema at https://x/y.json: Get "https://x/y.json": GET https://x/y.json giving up after 3 attempt(s)`: true,
		"error while downloading schema at https://x/y.json - received HTTP status 403":                                            true,
		"failed parsing schema from https://x/y.json: unexpected EOF":                                                              true,
		"failed to write cache to disk: permission denied":                                                                         true,
		"could not find schema at https://x/y.json":                                                                                false,
		"problem validating schema. Check JSON formatting: jsonschema validation failed":                                           false,
		"missing 'kind' key": false,
	} {
		if got := schemaUnavailable(msg); got != want {
			t.Errorf("schemaUnavailable(%q) = %v, want %v", msg, got, want)
		}
	}
}
