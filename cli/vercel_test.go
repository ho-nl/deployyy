package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
)

// fakeVercel puts a Vercel CLI in PATH that answers each address from answers and records the addresses.
func fakeVercel(t *testing.T, answers map[string]string) func() string {
	if runtime.GOOS == "windows" {
		t.Skip("fake vercel CLI uses sh")
	}
	folder := t.TempDir()
	script := `#!/bin/sh
if [ "$2" = "--help" ]; then echo "vercel api [endpoint] [options]"; exit 0; fi
if [ "$1" = whoami ]; then exit 0; fi
[ "$2" = "/v2/teams?limit=100" ] || [ "$1 $3 $4 $5" = "api --raw --scope acme-vercel" ] || { echo "arguments: $*" >&2; exit 2; }
echo "$2" >> "` + folder + `/calls"
case "$2" in
`
	for address, answer := range answers {
		script += "'" + address + "') cat <<'JSON'\n" + answer + "\nJSON\n;;\n"
	}
	script += `*) echo '{"error":{"code":"not_found","message":"Not found"}}'; exit 1;;
esac
`
	if err := os.WriteFile(filepath.Join(folder, "vercel"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", folder+":/usr/bin:/bin")
	return func() string {
		calls, _ := os.ReadFile(filepath.Join(folder, "calls"))
		return string(calls)
	}
}

// fakeConsole answers the GraphQL calls of the import and keeps the inputs of the mutations.
type fakeConsole struct {
	config, manifest, project string
	// The branches that hold the root directory, and the default branch.
	branches          []string
	fallback          string
	connectionEntries []string
	connections       []connectionOption
	reads             int
	inputs            map[string][]any
}

// checkVariables checks that each branch variable targets staging or preview alone, matching the operator rule.
func checkVariables(t *testing.T, raw any) {
	t.Helper()
	list, _ := raw.([]any)
	for _, item := range list {
		variable, _ := item.(map[string]any)
		target, _ := variable["target"].(map[string]any)
		branch, _ := target["branch"].(string)
		levels, _ := target["levels"].([]any)
		if branch != "" && (len(levels) != 1 || (levels[0] != "STAGING" && levels[0] != "PREVIEW")) {
			t.Errorf("variable %v on branch %q has targets %v; a branch applies to STAGING or PREVIEW alone", variable["key"], branch, levels)
		}
	}
}

func (console *fakeConsole) start(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	console.inputs = map[string][]any{}
	if console.branches == nil {
		console.branches = []string{"main", "beta", "test"}
	}
	step := waitStep
	waitStep = time.Millisecond
	t.Cleanup(func() { waitStep = step })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string
			Variables map[string]any
		}
		json.NewDecoder(r.Body).Decode(&request)
		mutation := func(name, answer string) {
			console.inputs[name] = append(console.inputs[name], request.Variables["input"])
			io.WriteString(w, answer)
		}
		switch {
		case strings.Contains(request.Query, "projectCreate("):
			checkVariables(t, request.Variables["input"].(map[string]any)["firstApp"].(map[string]any)["variables"])
			mutation("projectCreate", `{"data":{"projectCreate":{"app":{"id":"app-1"}}}}`)
		case strings.Contains(request.Query, "appCreate("):
			checkVariables(t, request.Variables["input"].(map[string]any)["app"].(map[string]any)["variables"])
			mutation("appCreate", `{"data":{"appCreate":{"app":{"id":"app-2"}}}}`)
		case strings.Contains(request.Query, "appEnvironmentCreate("):
			mutation("appEnvironmentCreate", `{"data":{"appEnvironmentCreate":{"app":{"id":"app-1"}}}}`)
		case strings.Contains(request.Query, "domainAdd("):
			host := request.Variables["host"].(string)
			console.inputs["domainAdd"] = append(console.inputs["domainAdd"], request.Variables["entry"].(string)+" "+host)
			if host == "held.example.com" {
				io.WriteString(w, `{"errors":[{"message":"Another app holds held.example.com"}]}`)
				return
			}
			io.WriteString(w, `{"data":{"domainAdd":{"domains":[{"id":"id-of-`+host+`","host":"`+host+`"}]}}}`)
		case strings.Contains(request.Query, "domainUpdate("):
			console.inputs["domainUpdate"] = append(console.inputs["domainUpdate"], request.Variables)
			io.WriteString(w, `{"data":{"domainUpdate":{"id":"entry"}}}`)
		case strings.Contains(request.Query, "environmentCreationOptions"):
			// The platform reads the branches a moment after the create.
			console.reads++
			if console.reads == 1 {
				io.WriteString(w, `{"data":{"node":{"environmentCreationOptions":{"branches":[]}}}}`)
				return
			}
			io.WriteString(w, `{"data":{"node":{"environmentCreationOptions":{"branches":["beta","test"]}}}}`)
		case strings.Contains(request.Query, "environments(filter"):
			io.WriteString(w, `{"data":{"node":{"environments":{"nodes":[{"entries":[{"id":"admin","platformHosts":false},{"id":"web-of-`+request.Variables["branch"].(string)+`","platformHosts":true}]}]}}}}`)
		case strings.Contains(request.Query, "folderHead"):
			fallback := cmp.Or(console.fallback, "main")
			facts := map[string]any{"defaultBranchRef": map[string]string{"name": fallback}}
			fact := func(key, branch string) {
				if slices.Contains(console.branches, branch) {
					facts["folder"+key], facts["code"+key] = map[string]string{"__typename": "GitHub_Tree"}, map[string]string{"name": "GraphCommerce 10"}
				}
			}
			fact("Head", fallback)
			for index := 0; request.Variables[fmt.Sprintf("branch%d", index)] != nil; index++ {
				fact(strconv.Itoa(index), request.Variables[fmt.Sprintf("branch%d", index)].(string))
			}
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"viewer": map[string]any{"githubRepository": facts}}})
		case strings.Contains(request.Query, "githubRepository"):
			if !strings.HasSuffix(request.Variables["ts"].(string), ":apps/web/next.config.ts") {
				t.Errorf("config address: %v", request.Variables["ts"])
			}
			text := func(value string) any {
				if value == "" {
					return nil
				}
				return map[string]string{"text": value}
			}
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"viewer": map[string]any{"githubRepository": map[string]any{
				"folder":   map[string]any{"entries": []any{}},
				"configTS": text(console.config), "package": text(console.manifest),
				"vercel": text(`{"crons":[{"path":"/api/cron","schedule":"0 5 * * *"}],"redirects":[]}`),
			}}}})
		case strings.Contains(request.Query, "appCreationOptions"):
			entries := console.connectionEntries
			if entries == nil {
				entries = []string{}
			}
			conns := console.connections
			if conns == nil {
				conns = []connectionOption{}
			}
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"node": map[string]any{"appCreationOptions": map[string]any{
				"recipe":            map[string]any{"name": "nextjs", "displayName": "Next.js"},
				"images":            []map[string]any{{"name": "app", "traits": []string{"NODE"}, "staticOutput": false}},
				"processes":         []map[string]any{{"name": "web", "kind": "WEB", "traits": []string{"NODE"}}},
				"connectionEntries": entries,
				"connections":       conns,
			}}}})
		case strings.Contains(request.Query, "projects(filter"):
			io.WriteString(w, `{"data":{"team":{"projects":{"nodes":[{"slug":"demos","displayName":"Demo shops"}]}}}}`)
		case strings.Contains(request.Query, "project(team"):
			io.WriteString(w, `{"data":{"project":`+console.project+`}}`)
		case strings.Contains(request.Query, "team(slug"):
			io.WriteString(w, `{"data":{"team":{"id":"team-1"}}}`)
		case strings.Contains(request.Query, "teams {"):
			io.WriteString(w, `{"data":{"viewer":{"teams":{"nodes":[{"id":"team-3","slug":"other","name":"Other","viewerAccess":{"membershipRoles":[]}},{"id":"team-2","slug":"zoo","name":"Zoo","viewerAccess":{"membershipRoles":["DEVELOPER"]}},{"id":"team-1","slug":"acme","name":"Acme","viewerAccess":{"membershipRoles":["OWNER"]}}]}}}}`)
		default:
			t.Errorf("unexpected query %s", request.Query)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("DEPLOYYY_API", server.URL)
}

var vercelAnswers = map[string]string{
	"/v2/teams?limit=100": `{"teams":[{"slug":"acme-vercel","name":"Acme"}]}`,
	"/v10/projects?limit=100": `{"projects":[
		{"id":"prj_1","name":"web","framework":"nextjs","buildCommand":"pnpm build:web","installCommand":null,"outputDirectory":null,"rootDirectory":"apps/web","nodeVersion":"24.x","targets":{"production":{"id":"dpl_1","meta":{"githubCommitRef":"main"}}},"link":{"type":"github","org":"acme","repo":"Shop","productionBranch":"main"}},
		{"id":"prj_2","name":"lab","framework":null,"nodeVersion":"24.x","link":{"type":"gitlab"}}],"pagination":{"count":2,"next":null,"prev":null}}`,
	"/v10/projects/prj_1/env": `{"envs":[
		{"id":"e1","key":"API_URL","type":"plain","target":["production","preview","development"],"comment":"The shop API"},
		{"id":"e2","key":"API_KEY","type":"encrypted","value":"ciphertext","target":["production"]},
		{"id":"e3","key":"STRIPE_KEY","type":"sensitive","target":["production","preview"]},
		{"id":"e4","key":"FLAG","type":"encrypted","target":"preview","gitBranch":"beta"},
		{"id":"e9","key":"PREVIEW_FLAG","type":"encrypted","target":["preview"],"gitBranch":"feature/x"},
		{"id":"e6","key":"TOKEN","type":"sensitive","target":[],"customEnvironmentIds":["env_1"]},
		{"id":"e7","key":"MODE","type":"plain","target":[],"customEnvironmentIds":["env_1"]},
		{"id":"e8","key":"OLD","type":"sensitive","target":["preview"],"gitBranch":"gone"},
		{"id":"e5","key":"VERCEL_URL","type":"system","target":["production"]}]}`,
	"/v1/env?projectId=prj_1": `{"data":[
		{"id":"s1","key":"API_KEY","type":"encrypted","target":["production","preview"]}],"pagination":{"count":1,"next":null,"prev":null}}`,
	"/v9/projects/prj_1/domains?limit=100": `{"domains":[
		{"name":"web.vercel.app","verified":true},{"name":"held.example.com","verified":true},{"name":"shop.example.com","verified":true},
		{"name":"beta.example.com","gitBranch":"beta","verified":true},{"name":"gone.example.com","gitBranch":"gone","verified":true},
		{"name":"test.example.com","customEnvironmentId":"env_1","verified":true},
		{"name":"www.example.com","redirect":"shop.example.com","verified":true}],"pagination":{"count":3,"next":null,"prev":null}}`,
	"/v9/projects/prj_1/custom-environments": `{"environments":[{"id":"env_1","slug":"test","type":"preview","branchMatcher":{"type":"equals","pattern":"test"}}]}`,
	"/v9/projects/prj_2/custom-environments": `{"environments":[]}`,
	"/v1/projects/prj_1/env/e7":              `{"type":"plain","value":"test"}`,
	"/v10/projects/prj_2/env":                `{"envs":[]}`,
	"/v1/env?projectId=prj_2":                `{"data":[],"pagination":{"count":0,"next":null,"prev":null}}`,
	"/v9/projects/prj_2/domains?limit=100":   `{"domains":[],"pagination":{"count":0,"next":null,"prev":null}}`,
	"/v13/deployments/dpl_1":                 `{"nodeVersion":"18.x","projectSettings":{"nodeVersion":"24.x"}}`,
	"/v1/projects/prj_1/env/e1":              `{"type":"plain","value":"https://api.example.com/${id}"}`,
	"/v1/projects/prj_1/env/e2":              `{"type":"encrypted","value":"production-key","decrypted":true}`,
	"/v1/projects/prj_1/env/e4":              `{"type":"encrypted","value":"","decrypted":true}`,
	"/v1/projects/prj_1/env/e9":              `{"type":"encrypted","value":"on","decrypted":true}`,
	"/v1/env/s1":                             `{"type":"encrypted","value":"shared-key","decrypted":true}`,
}

// The report names the missing values, the domains and what stays at Vercel. The report reads no value and writes nothing.
func TestImportVercelReports(t *testing.T) {
	calls := fakeVercel(t, vercelAnswers)
	console := &fakeConsole{config: "export default {}", manifest: `{}`, project: "null"}
	console.start(t)
	output, err := run(t, "", "import", "vercel", "--vercel-team", "acme-vercel", "--team", "acme")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"  Repository     acme/Shop\n",
		"  Root directory apps/web\n",
		"  App            acme/shop/web\n",
		"  Node.js        18\n",
		"  Production     main (GraphCommerce 10)\n                 held.example.com\n                 shop.example.com\n                 www.example.com, redirect to shop.example.com\n",
		"  Staging        test (GraphCommerce 10)\n                 test.example.com\n",
		"  Staging        beta (GraphCommerce 10)\n                 beta.example.com\n",
		"  Missing value  TOKEN (branch test)\n",
		"  Note           OLD of branch gone is a Secret: add the value after the import\n",
		"  Note           Folder apps/web does not exist on branch gone of acme/Shop: the environment is not imported\n",
		"  Missing value  STRIPE_KEY (production)\n",
		"  Missing value  STRIPE_KEY (staging and preview)\n",
		"  Note           Cron job /api/cron (0 5 * * *) is not imported\n",
		"  Note           vercel.json sets redirects, which Deployyy does not read\n",
		"  Refused        Deployyy imports from GitHub. The code of the project is at gitlab\n",
	} {
		if !strings.Contains(output, line) {
			t.Errorf("no line %q in\n%s", line, output)
		}
	}
	if strings.Contains(calls(), "/env/") || len(console.inputs) > 0 {
		t.Errorf("the report reads values or writes: %s %v", calls(), console.inputs)
	}
}

// A missing value, or a static export, stops the create before the first value and the first write.
func TestImportVercelCreatesNothingWhileBlocked(t *testing.T) {
	calls := fakeVercel(t, vercelAnswers)
	console := &fakeConsole{config: "export default {}", manifest: `{}`, project: "null"}
	console.start(t)
	values := filepath.Join(t.TempDir(), "values.env")
	os.WriteFile(values, []byte("STRIPE_KEY=sk_live\n"), 0o600)
	tokens := filepath.Join(t.TempDir(), "test.env")
	os.WriteFile(tokens, []byte("TOKEN=token\n"), 0o600)
	pulled := filepath.Join(t.TempDir(), "pulled.env")
	os.WriteFile(pulled, []byte("STRIPE_KEY=\"[SENSITIVE]\"\n"), 0o600)
	arguments := []string{"import", "vercel", "web", "--vercel-team", "acme-vercel", "--team", "acme", "--create", "--production-env", values, "--branch-env", "test=" + tokens, "--preview-env"}

	output, err := run(t, "", append(arguments, pulled)...)
	if err == nil || strings.Contains(output, "STRIPE_KEY (production)") || !strings.Contains(output, "STRIPE_KEY (staging and preview)") {
		t.Errorf("a missing preview value: %v\n%s", err, output)
	}
	console.config = `const config = { output: "export" }`
	output, err = run(t, "", append(arguments, values)...)
	if err == nil || !strings.Contains(output, "Refused        The Next.js config sets output: 'export'") {
		t.Errorf("a static export: %v\n%s", err, output)
	}
	if strings.Contains(calls(), "/env/") || len(console.inputs) > 0 {
		t.Errorf("a blocked import reads values or writes: %s %v", calls(), console.inputs)
	}
}

func TestImportVercelCreates(t *testing.T) {
	fakeVercel(t, vercelAnswers)
	console := &fakeConsole{config: "export default {}", manifest: `{}`, project: "null"}
	console.start(t)
	production, preview, tokens := filepath.Join(t.TempDir(), "production.env"), filepath.Join(t.TempDir(), "preview.env"), filepath.Join(t.TempDir(), "test.env")
	os.WriteFile(tokens, []byte("TOKEN=token\n"), 0o600)
	os.WriteFile(production, []byte("export STRIPE_KEY='sk_live'\n"), 0o600)
	os.WriteFile(preview, []byte("STRIPE_KEY=sk_test # test mode\n"), 0o600)
	arguments := []string{"import", "vercel", "web", "--vercel-team", "acme-vercel", "--team", "acme", "--create", "--production-env", production, "--preview-env", preview, "--branch-env", "test=" + tokens}

	output, err := run(t, "", arguments...)
	if err != nil || !strings.Contains(output, "/acme/shop/web/~/setup\n") || !strings.Contains(output, "Domain held.example.com is not added: Another app holds held.example.com") {
		t.Fatalf("create: %v\n%s", err, output)
	}
	if strings.Contains(output, "sk_live") || strings.Contains(output, "production-key") {
		t.Errorf("the output holds a value: %s", output)
	}
	environments, _ := json.Marshal(console.inputs["appEnvironmentCreate"])
	if string(environments) != `[{"appId":"app-1","branch":"test","level":"STAGING"},{"appId":"app-1","branch":"beta","level":"STAGING"}]` {
		t.Errorf("environments: %s", environments)
	}
	if hosts := fmt.Sprint(console.inputs["domainAdd"]); hosts != "[web-of-main held.example.com web-of-main shop.example.com web-of-main www.example.com web-of-test test.example.com web-of-beta beta.example.com]" {
		t.Errorf("domains: %s", hosts)
	}
	redirects, _ := json.Marshal(console.inputs["domainUpdate"])
	if string(redirects) != `[{"id":"id-of-www.example.com","input":{"redirectTo":"id-of-shop.example.com"}}]` {
		t.Errorf("redirects: %s", redirects)
	}
	input := console.inputs["projectCreate"][0].(map[string]any)
	if input["slug"] != "shop" || input["teamId"] != "team-1" {
		t.Errorf("project: %v", input)
	}
	var want map[string]any
	json.Unmarshal([]byte(`{"slug":"web","previews":true,"mainLevel":"PROD",
		"source":{"import":{"repository":"acme/Shop","branch":"main","rootDirectory":"apps/web"}},
		"images":[{"name":"app","buildCommand":"pnpm build:web","buildArgs":[{"name":"NODE_VERSION","value":"18"}]}],
		"variables":[
			{"key":"API_URL","secret":false,"value":"https://api.example.com/\\${id}","note":"The shop API","target":{"levels":["PRODUCTION","STAGING","PREVIEW","DEVELOPMENT"]}},
			{"key":"API_KEY","secret":false,"value":"production-key","target":{"levels":["PRODUCTION"]}},
			{"key":"STRIPE_KEY","secret":true,"value":"sk_live","target":{"levels":["PRODUCTION"]}},
			{"key":"STRIPE_KEY","secret":true,"value":"sk_test","target":{"levels":["STAGING","PREVIEW"]}},
			{"key":"FLAG","secret":false,"value":"","target":{"levels":["STAGING"],"branch":"beta"}},
			{"key":"PREVIEW_FLAG","secret":false,"value":"on","target":{"levels":["PREVIEW"],"branch":"feature/x"}},
			{"key":"TOKEN","secret":true,"value":"token","target":{"levels":["STAGING"],"branch":"test"}},
			{"key":"MODE","secret":false,"value":"test","target":{"levels":["STAGING"],"branch":"test"}},
			{"key":"API_KEY","secret":false,"value":"shared-key","target":{"levels":["STAGING","PREVIEW"]}}]}`), &want)
	if !reflect.DeepEqual(input["firstApp"], want) {
		got, _ := json.MarshalIndent(input["firstApp"], "", "  ")
		t.Errorf("app: %s", got)
	}

	// An existing project takes the app, and an existing app stays as it is.
	console.project = `{"id":"project-1","apps":{"nodes":[]}}`
	if _, err := run(t, "", arguments...); err != nil || len(console.inputs["appCreate"]) != 1 || console.inputs["appCreate"][0].(map[string]any)["projectId"] != "project-1" {
		t.Errorf("an app of an existing project: %v %v", err, console.inputs["appCreate"])
	}
	console.project = `{"id":"project-1","apps":{"nodes":[{"slug":"web"}]}}`
	output, err = run(t, "", arguments...)
	if err != nil || !strings.Contains(output, "web exists: ") || len(console.inputs["appCreate"]) != 1 {
		t.Errorf("an existing app: %v\n%s", err, output)
	}
}

// An older Vercel CLI deploys the folder "api" for the command api, so the import stops before the first call.
func TestImportVercelNeedsTheCommandAPI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake vercel CLI uses sh")
	}
	folder := t.TempDir()
	os.WriteFile(filepath.Join(folder, "vercel"), []byte("#!/bin/sh\n[ \"$2\" = --help ] || touch "+folder+"/deployed\necho 'vercel deploy [project-path]'\n"), 0o755)
	t.Setenv("PATH", folder+":/usr/bin:/bin")
	setHome(t)
	if _, err := run(t, "", "import", "vercel", "--vercel-team", "acme-vercel", "--team", "acme"); err == nil || !strings.Contains(err.Error(), "newest Vercel CLI") {
		t.Errorf("an older Vercel CLI: %v", err)
	}
	if _, err := os.Stat(folder + "/deployed"); err == nil {
		t.Error("the import calls an older Vercel CLI")
	}
}

func TestImportVercelNeedsASignIn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake vercel CLI uses sh")
	}
	folder := t.TempDir()
	os.WriteFile(filepath.Join(folder, "vercel"), []byte("#!/bin/sh\n[ \"$2\" = --help ] && echo 'vercel api [endpoint]' && exit 0\n[ $1 = whoami ] || touch "+folder+"/called\nexit 1\n"), 0o755)
	t.Setenv("PATH", folder+":/usr/bin:/bin")
	if _, err := run(t, "", "import", "vercel", "--vercel-team", "acme-vercel", "--team", "acme"); err == nil || !strings.Contains(err.Error(), "vercel login") {
		t.Errorf("a signed-out Vercel CLI: %v", err)
	}
	if _, err := os.Stat(folder + "/called"); err == nil {
		t.Error("the import starts a sign-in without a terminal")
	}
}

// converse runs the CLI in a terminal: each step waits for its text and types its answer.
func converse(t *testing.T, steps [][2]string, arguments ...string) (string, error) {
	t.Setenv("ACCESSIBLE", "1")
	terminal, side, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	stdin, stdout := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = side, side
	defer func() { os.Stdin, os.Stdout = stdin, stdout }()
	talk := make(chan string, 1)
	go func() {
		output, from, buffer := "", 0, make([]byte, 4096)
		for {
			read, err := terminal.Read(buffer)
			output += string(buffer[:read])
			for len(steps) > 0 && strings.Contains(output[from:], steps[0][0]) {
				from += strings.Index(output[from:], steps[0][0]) + len(steps[0][0])
				// The program turns the echo off after its question.
				time.Sleep(50 * time.Millisecond)
				io.WriteString(terminal, steps[0][1]+"\r")
				steps = steps[1:]
			}
			if err != nil {
				talk <- output
				return
			}
		}
	}()
	root := rootCommand()
	root.SetArgs(arguments)
	err = root.ExecuteContext(t.Context())
	side.Close()
	return <-talk, err
}

// In a terminal, the import asks for the teams, the projects and the missing values, and creates after a confirmation.
func TestImportVercelAsks(t *testing.T) {
	fakeVercel(t, vercelAnswers)
	console := &fakeConsole{config: "export default {}", manifest: `{}`, project: "null"}
	console.start(t)
	preview := filepath.Join(t.TempDir(), "preview.env")
	os.WriteFile(preview, []byte("STRIPE_KEY=sk_test\n"), 0o600)
	steps := [][2]string{
		{"between 1 and 2", "1"},                           // Acme: the teams stand in the order of their names.
		{"between 0 and 1", "1"}, {"between 0 and 1", "0"}, // web, then the end of the list.
		{"1. New project shop", "1"}, // New project shop.
		{"between 1 and 3", "1"},     // Type each value.
		{"STRIPE_KEY (production)", "sk_live"}, {"STRIPE_KEY (staging and preview)", ""}, {"TOKEN (branch test)", "token"},
		{"between 1 and 3", "2"}, // Read a .env file.
		{".env file of staging and preview", preview},
		{"between 1 and 3", "2"}, // Change names.
		{"Project of web", "store"}, {"App of web", "front"},
		{"between 1 and 3", "1"}, // Create.
	}
	output, err := converse(t, steps, "import", "vercel")
	if err != nil || len(console.inputs["projectCreate"]) != 1 {
		t.Fatalf("%v\n%s", err, output)
	}
	if strings.Contains(output, "sk_live") || strings.Contains(output, "lab") || strings.Contains(output, "Other") {
		t.Errorf("the output holds a value or a project without a GitHub repository: %s", output)
	}
	body, _ := json.Marshal(console.inputs["projectCreate"][0])
	for _, part := range []string{`"value":"sk_live"`, `"value":"sk_test"`, `"teamId":"team-1"`, `"slug":"store"`, `"slug":"front"`} {
		if !strings.Contains(string(body), part) {
			t.Errorf("no %s in %s", part, body)
		}
	}

	output, err = converse(t, [][2]string{{"1. New project shop", "1"}, {"between 1 and 3", "3"}}, "import", "vercel", "web", "--team", "acme")
	if err == nil || len(console.inputs["projectCreate"]) != 1 {
		t.Errorf("a skipped project: %v\n%s", err, output)
	}

	// The app joins an existing project, and the project keeps its name.
	console.project = `{"id":"project-1","apps":{"nodes":[]}}`
	output, err = converse(t, [][2]string{
		{"2. Demo shops (demos)", "2"}, {"between 1 and 3", "1"}, {"STRIPE_KEY (production)", "a"}, {"STRIPE_KEY (staging and preview)", "b"}, {"TOKEN (branch test)", "c"},
		{"between 1 and 3", "2"}, {"App of web", "front"}, {"between 1 and 3", "1"},
	}, "import", "vercel", "web", "--team", "acme")
	if err != nil || len(console.inputs["appCreate"]) != 1 || !strings.Contains(output, "/acme/demos/front/~/setup") {
		t.Errorf("an existing project: %v\n%s", err, output)
	}

	// The project of the Git repository of the current folder is selected.
	t.Chdir(t.TempDir())
	for _, arguments := range [][]string{{"init", "-q"}, {"remote", "add", "fork", "git@github.com:person/shop.git"}, {"remote", "add", "origin", "git@github.com:Acme/shop.git"}} {
		if output, err := exec.Command("git", arguments...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, output)
		}
	}
	output, err = converse(t, [][2]string{{"✓ web  acme/Shop  apps/web", "0"}, {"1. New project shop", "1"}, {"between 1 and 3", "3"}}, "import", "vercel", "--team", "acme")
	if err == nil || !strings.Contains(output, "Missing values of web") {
		t.Errorf("the project of the current repository: %v\n%s", err, output)
	}
}

// Production follows another branch when the branch of Vercel lacks the root directory.
func TestImportVercelProductionBranch(t *testing.T) {
	fakeVercel(t, vercelAnswers)
	arguments := []string{"import", "vercel", "web", "--vercel-team", "acme-vercel", "--team", "acme"}
	console := &fakeConsole{branches: []string{}, project: "null"}
	console.start(t)
	report, err := run(t, "", arguments...)
	if err != nil || !strings.Contains(report, "  Refused        Folder apps/web does not exist on branch main of acme/Shop\n") {
		t.Fatalf("%v\n%s", err, report)
	}
	console = &fakeConsole{branches: []string{"beta"}, fallback: "beta", project: "null"}
	console.start(t)
	report, err = run(t, "", arguments...)
	if err != nil || strings.Contains(report, "Staging") || !strings.Contains(report, "  Production     beta (GraphCommerce 10)\n") || !strings.Contains(report, "on branch main of acme/Shop: production follows beta\n") || !strings.Contains(report, "beta.example.com\n") {
		t.Fatalf("%v\n%s", err, report)
	}

	// The live site comes from another branch than the settings of Vercel name.
	answers := maps.Clone(vercelAnswers)
	answers["/v10/projects?limit=100"] = strings.Replace(answers["/v10/projects?limit=100"], `"githubCommitRef":"main"`, `"githubCommitRef":"beta"`, 1)
	fakeVercel(t, answers)
	console = &fakeConsole{project: "null"}
	console.start(t)
	report, err = run(t, "", arguments...)
	if err != nil || strings.Contains(report, "Staging        beta") || !strings.Contains(report, "  Production     beta (GraphCommerce 10)\n") || !strings.Contains(report, "production follows beta\n") {
		t.Errorf("%v\n%s", err, report)
	}
}

func TestImportVercelRefusesNextWithoutAStandaloneServer(t *testing.T) {
	fakeVercel(t, vercelAnswers)
	console := &fakeConsole{manifest: `{"dependencies":{"next":"10.0.5"}}`, project: "null"}
	console.start(t)
	report, err := run(t, "", "import", "vercel", "web", "--vercel-team", "acme-vercel", "--team", "acme")
	if err != nil || !strings.Contains(report, "Next.js 10 makes no standalone server") {
		t.Fatalf("%v\n%s", err, report)
	}
}

func TestImportVercelGatewayConnection(t *testing.T) {
	fakeVercel(t, vercelAnswers)
	m2 := connectionOption{
		Name:          "magento",
		Entry:         "storefront",
		Branches:      []string{"m2-246", "m2-247"},
		DefaultBranch: "m2-246",
	}
	m2.App.ID = "gid://deployyy/App/demos-magento"
	m2.App.Slug = "magento"
	m2.App.DisplayName = "magento"
	m2.App.Project.Slug = "demos"
	m2.App.Project.DisplayName = "Demo shops"

	// Non-interactive import into existing project prefills the single same-project gateway.
	console := &fakeConsole{
		project:           `{"id":"project-1","apps":{"nodes":[]}}`,
		connectionEntries: []string{"storefront"},
		connections:       []connectionOption{m2},
	}
	console.start(t)
	report, err := run(t, "", "import", "vercel", "web", "--vercel-team", "acme-vercel", "--team", "acme", "--project", "demos")
	if err != nil {
		t.Fatalf("%v\n%s", err, report)
	}
	if !strings.Contains(report, "  Connection     magento / storefront\n") {
		t.Fatalf("expected prefilled connection in report:\n%s", report)
	}

	// Interactive import prompts for gateway and fallbackBranch, and sends them in appCreate.
	output, err := converse(t, [][2]string{
		{"2. Demo shops (demos)", "2"},
		{"Link gateway for web", "1"},
		{"Fallback branch of magento / storefront", "3"},
		{"between 1 and 3", "1"},
		{"STRIPE_KEY (production)", "a"},
		{"STRIPE_KEY (staging and preview)", "b"},
		{"TOKEN (branch test)", "c"},
		{"between 1 and 3", "1"},
	}, "import", "vercel", "web", "--team", "acme")
	if err != nil || len(console.inputs["appCreate"]) != 1 {
		t.Fatalf("interactive gateway import: %v\n%s", err, output)
	}
	if !strings.Contains(output, "  Connection     magento / storefront (fallback: m2-247)") {
		t.Fatalf("expected fallback connection in output:\n%s", output)
	}
	body, _ := json.Marshal(console.inputs["appCreate"][0])
	for _, part := range []string{`"appId":"gid://deployyy/App/demos-magento"`, `"name":"magento"`, `"fallbackBranch":"m2-247"`} {
		if !strings.Contains(string(body), part) {
			t.Errorf("missing %s in appCreate input: %s", part, body)
		}
	}
}
