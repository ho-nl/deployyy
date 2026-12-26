package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGraphQLFileAutoIdempotencyAndSDL(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "tok-1")

	var gotIdempotencyKeys []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		gotIdempotencyKeys = append(gotIdempotencyKeys, r.Header.Get("Idempotency-Key"))
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "__type(name: $name)"):
			name, _ := req.Variables["name"].(string)
			if name == "MissingType" {
				_, _ = w.Write([]byte(`{"data":{"__type":null}}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":{"__type":{
				"kind":"INPUT_OBJECT",
				"name":"AppSettingsInput",
				"description":"Plain settings of an app.",
				"inputFields":[
					{"name":"addressStem","description":"Custom deployyy.app label.","type":{"kind":"SCALAR","name":"String"}},
					{"name":"previews","type":{"kind":"NON_NULL","ofType":{"kind":"SCALAR","name":"Boolean"}},"defaultValue":"true"}
				]
			}}}`))
		case strings.Contains(req.Query, "__schema"):
			_, _ = w.Write([]byte(`{"data":{"__schema":{
				"queryType":{"name":"Query"},
				"mutationType":{"name":"Mutation"},
				"types":[
					{"kind":"SCALAR","name":"String"},
					{"kind":"SCALAR","name":"DateTime"},
					{"kind":"ENUM","name":"Level","enumValues":[{"name":"PROD"},{"name":"STAGING","isDeprecated":true,"deprecationReason":"Use PROD"}]},
					{"kind":"OBJECT","name":"Query","fields":[{"name":"ping","args":[],"type":{"kind":"NON_NULL","ofType":{"kind":"SCALAR","name":"String"}}}]}
				]
			}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"ok":true}}`))
		}
	}))
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)

	// Query sends no Idempotency-Key header.
	if _, err := run(t, "", "graphql", "{ ok }"); err != nil {
		t.Fatal(err)
	}
	if gotIdempotencyKeys[len(gotIdempotencyKeys)-1] != "" {
		t.Errorf("query sent unexpected Idempotency-Key: %q", gotIdempotencyKeys[len(gotIdempotencyKeys)-1])
	}

	// Mutation auto-attaches Idempotency-Key header.
	if _, err := run(t, "", "graphql", "# comment\nmutation { doThing }"); err != nil {
		t.Fatal(err)
	}
	if got := gotIdempotencyKeys[len(gotIdempotencyKeys)-1]; got == "" {
		t.Error("mutation did not auto-attach Idempotency-Key header")
	}

	// Explicit --idempotency-key overrides generated header.
	if _, err := run(t, "", "graphql", "--idempotency-key", "custom-key-1", "mutation { doThing }"); err != nil {
		t.Fatal(err)
	}
	if got := gotIdempotencyKeys[len(gotIdempotencyKeys)-1]; got != "custom-key-1" {
		t.Errorf("explicit Idempotency-Key = %q, want custom-key-1", got)
	}

	// -f reads document from a file.
	queryFile := filepath.Join(t.TempDir(), "op.graphql")
	if err := os.WriteFile(queryFile, []byte("mutation { fromFile }"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := run(t, "", "graphql", "-f", queryFile); err != nil || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("graphql -f: out=%q err=%v", out, err)
	}

	// --sdl prints compact SDL for named type.
	out, err := run(t, "", "graphql", "--sdl", "AppSettingsInput")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"Plain settings of an app."`,
		`input AppSettingsInput {`,
		`addressStem: String`,
		`previews: Boolean! = true`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("sdl output missing %q:\n%s", want, out)
		}
	}

	// --sdl with missing type errors cleanly.
	if _, err := run(t, "", "graphql", "--sdl", "MissingType"); err == nil || !strings.Contains(err.Error(), "MissingType") {
		t.Errorf("expected missing type error, got %v", err)
	}

	// --sdl with no args prints full schema without built-in scalars.
	fullSDL, err := run(t, "", "graphql", "--sdl")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fullSDL, "schema {\n  query: Query\n  mutation: Mutation\n}") || !strings.Contains(fullSDL, "scalar DateTime") || strings.Contains(fullSDL, "scalar String") {
		t.Errorf("unexpected full SDL:\n%s", fullSDL)
	}
}

func TestStatusAndWait(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "tok-1")
	oldPoll := pollEvery
	pollEvery = time.Millisecond
	defer func() { pollEvery = oldPoll }()

	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		var changes string
		switch calls {
		case 1:
			changes = `[{"__typename":"BuildChange","id":"b1","state":"RUNNING","waiting":false,"trigger":"Push","message":"Building","reason":"feat","sha":"abc123456789"}]`
		case 2:
			changes = `[{"__typename":"BuildChange","id":"b1","state":"SUCCEEDED","waiting":false,"trigger":"Push","message":"Succeeded","reason":"feat","sha":"abc123456789"}]`
		default:
			changes = `[
				{"__typename":"DeploymentChange","id":"d1","state":"SUCCEEDED","waiting":false,"trigger":"Build","message":"Succeeded","reason":"feat","deploy":{"sha":"abc1234"}},
				{"__typename":"BuildChange","id":"b1","state":"SUCCEEDED","waiting":false,"trigger":"Push","message":"Succeeded","reason":"feat","sha":"abc123456789"}
			]`
		}
		_, _ = w.Write([]byte(`{"data":{"viewer":{"teams":{"nodes":[{"projects":{"nodes":[{"apps":{"nodes":[{"environments":{"nodes":[{
			"id":"env-1","branch":"main","level":"PROD",
			"status":{"phase":"READY","url":"https://app.deployyy.app"},
			"allChanges":{"nodes":` + changes + `}
		}]}}]}}]}}]}}}}`))
	}))
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)

	out, err := run(t, "", "status", "acme/shop/web/main", "--wait")
	if err != nil {
		t.Fatalf("status --wait failed: %v", err)
	}
	if calls < 3 {
		t.Errorf("expected --wait to wait for deployment after build succeeded, got %d polls", calls)
	}
	if !strings.Contains(out, "https://app.deployyy.app") || !strings.Contains(out, "deployment") {
		t.Errorf("unexpected status output:\n%s", out)
	}
}

func TestEnvListSetAndRemove(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "tok-1")

	var createdInput, updatedInput map[string]any
	var deletedID string

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "variableCreate"):
			createdInput, _ = req.Variables["input"].(map[string]any)
			_, _ = w.Write([]byte(`{"data":{"variableCreate":{"id":"var-new"}}}`))
		case strings.Contains(req.Query, "variableUpdate"):
			updatedInput, _ = req.Variables["input"].(map[string]any)
			_, _ = w.Write([]byte(`{"data":{"variableUpdate":{"id":"var-existing"}}}`))
		case strings.Contains(req.Query, "variableDelete"):
			deletedID, _ = req.Variables["id"].(string)
			_, _ = w.Write([]byte(`{"data":{"variableDelete":"var-existing"}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"viewer":{"teams":{"nodes":[{"id":"team-1","projects":{"nodes":[{"id":"proj-1","apps":{"nodes":[{"id":"app-1","environments":{"nodes":[{
				"id":"env-1","branch":"main","level":"PROD",
				"variables":[
					{"id":"var-existing","key":"EXISTING","secret":false,"hasValue":true,"value":"old","provider":{"__typename":"StoredValue"},"target":{"projects":[{"id":"proj-1"}],"apps":[{"id":"app-1"}],"levels":["PRODUCTION"],"branches":[],"phases":["RUNTIME"]}},
					{"id":"var-s3","key":"MEDIA_SECRET_ACCESS_KEY","secret":true,"hasValue":true,"value":null,"provider":{"__typename":"ServiceValue","service":{"name":"media"}},"target":{"phases":["RUNTIME"]}},
					{"id":"var-plat","key":"DEPLOYYY_URL","secret":false,"hasValue":true,"value":"app.deployyy.app","provider":{"__typename":"PlatformValue","name":"DEPLOYYY_URL"},"target":{"phases":["BUILD","RUNTIME"]}}
				]
			}]}}]}}]}}]}}}}`))
		}
	}))
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)

	// list shows service secret by default and hides platform unless --all.
	out, err := run(t, "", "env", "list", "acme/shop/web/main")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "MEDIA_SECRET_ACCESS_KEY") || !strings.Contains(out, "service:media") || !strings.Contains(out, "(secret)") {
		t.Errorf("env list missing service secret:\n%s", out)
	}
	if strings.Contains(out, "DEPLOYYY_URL") {
		t.Errorf("env list should hide platform variables without --all:\n%s", out)
	}

	// set updates existing stored variable and creates new secret from stdin.
	out, err = run(t, "s3cr3t\n", "env", "set", "acme/shop/web/main", "EXISTING=newval", "UPLOAD_API_TOKEN=-", "--secret")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Updated EXISTING") || !strings.Contains(out, "Created UPLOAD_API_TOKEN") {
		t.Errorf("unexpected env set output:\n%s", out)
	}
	if updatedInput["value"] != "newval" || createdInput["value"] != "s3cr3t" || createdInput["secret"] != true {
		t.Errorf("unexpected set inputs: updated=%v created=%v", updatedInput, createdInput)
	}

	// rm deletes stored variable.
	out, err = run(t, "", "env", "rm", "acme/shop/web/main", "EXISTING")
	if err != nil || deletedID != "var-existing" || !strings.Contains(out, "Removed EXISTING") {
		t.Fatalf("env rm: out=%q deletedID=%q err=%v", out, deletedID, err)
	}
}

func TestProjectCreateAppCreateAndAddress(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "tok-1")

	var gotProjectCreate, gotAppCreate, gotAppUpdate map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(req.Query, "projectCreate("):
			gotProjectCreate, _ = req.Variables["input"].(map[string]any)
			_, _ = w.Write([]byte(`{"data":{"projectCreate":{"project":{"id":"proj-1","slug":"viewer"},"app":{"id":"app-1","slug":"viewer"}}}}`))
		case strings.Contains(req.Query, "appCreate("):
			gotAppCreate, _ = req.Variables["input"].(map[string]any)
			_, _ = w.Write([]byte(`{"data":{"appCreate":{"app":{"id":"app-2","slug":"api"}}}}`))
		case strings.Contains(req.Query, "appUpdate("):
			gotAppUpdate, _ = req.Variables["input"].(map[string]any)
			_, _ = w.Write([]byte(`{"data":{"appUpdate":{"app":{"addressStem":"rtxpt","formerAddressStems":["viewer-rtxpt"]}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"viewer":{"teams":{"nodes":[{"id":"team-1","projects":{"nodes":[{"id":"proj-1","apps":{"nodes":[{"id":"app-1"}]}}]}}]}}}}`))
		}
	}))
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)

	out, err := run(t, "", "project", "create", "acme/viewer", "--repo", "acme/viewer", "--service", "media:storage-s3", "--stem", "rtxpt")
	if err != nil {
		t.Fatalf("project create failed: %v", err)
	}
	if !strings.Contains(out, "Created acme/viewer/viewer") || gotProjectCreate["teamId"] != "team-1" || gotAppUpdate == nil {
		t.Errorf("unexpected project create state: out=%q create=%v update=%v", out, gotProjectCreate, gotAppUpdate)
	}

	out, err = run(t, "", "app", "create", "acme/viewer/api", "--repo", "acme/api", "--service", "db:database-postgres-17")
	if err != nil || !strings.Contains(out, "Created acme/viewer/api") || gotAppCreate["projectId"] != "proj-1" {
		t.Fatalf("app create failed: out=%q create=%v err=%v", out, gotAppCreate, err)
	}

	gotAppUpdate = nil
	out, err = run(t, "", "app", "address", "acme/viewer/viewer", "rtxpt")
	if err != nil || !strings.Contains(out, "https://rtxpt.deployyy.app") || !strings.Contains(out, "viewer-rtxpt") {
		t.Fatalf("app address failed: out=%q err=%v", out, err)
	}
}
