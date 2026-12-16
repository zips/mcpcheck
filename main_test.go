package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// The test binary doubles as a small MCP server: when MCPCHECK_FAKE_SERVER is
// set it plays the named part on standard input and output and exits.
func TestMain(m *testing.M) {
	if mode := os.Getenv("MCPCHECK_FAKE_SERVER"); mode != "" {
		fakeServer(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const goodTools = `[
  {"name": "search_notes", "title": "Search notes", "description": "Search saved notes by keyword and return the best matches.",
   "inputSchema": {"type": "object", "properties": {
   "query": {"type": "string", "description": "Words to look for"},
   "limit": {"type": "integer", "description": "How many results to return"}},
   "required": ["query"]}},
  {"name": "now", "description": "Return the current date and time in UTC.", "inputSchema": {"type": "object", "additionalProperties": false}}
]`

const badTools = `[
  {"name": "get weather!", "description": "Get the weather for a city, today or tomorrow.", "inputSchema": {"type": "object"}},
  {"name": "admin.users.list", "description": "List every user account on the server.", "inputSchema": {"type": "object"}},
  {"name": "run", "description": "Runs it.", "inputSchema": {"type": "object", "properties": {"cmd": {}, "mode": {"enum": ["a", "b"]}, "ok": true}, "required": ["cmd", "target"]}},
  {"name": "run", "inputSchema": {"type": "string"}},
  {"name": "nothing"},
  {"name": "", "description": "A tool without a name, which no client can call.", "inputSchema": {"type": "object", "properties": [], "required": "all"}}
]`

func fakeServer(mode string) {
	if mode == "exit" {
		return
	}
	out := bufio.NewWriter(os.Stdout)
	reply := func(id json.RawMessage, result string) {
		var line bytes.Buffer // messages are one per line, so the fixtures are squeezed onto one
		if err := json.Compact(&line, []byte(result)); err != nil {
			panic(err)
		}
		fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", id, line.String())
		out.Flush()
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Cursor    string          `json:"cursor"`
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil || request.Method == "" || request.ID == nil {
			continue // a notification, or the answer to our own ping
		}
		switch request.Method {
		case "initialize":
			switch mode {
			case "silent":
				continue
			case "noisy":
				fmt.Fprintln(out, "Server listening on stdio...")
			case "chatty":
				fmt.Fprintln(out, `{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"hello"}}`)
				fmt.Fprintln(out, `{"jsonrpc":"2.0","id":"srv-1","method":"roots/list"}`)
			}
			capabilities := `{"tools":{"listChanged":true},"logging":{}}`
			info := `{"name":"fake-notes","version":"1.2.3"}`
			if mode == "notools" {
				capabilities, info = `{"prompts":{}}`, `{}`
			}
			reply(request.ID, `{"protocolVersion":"2025-06-18","capabilities":`+capabilities+`,"serverInfo":`+info+`}`)
		case "tools/list":
			switch {
			case mode == "bad":
				reply(request.ID, `{"tools":`+badTools+`}`)
			case mode == "empty":
				reply(request.ID, `{"tools":[]}`)
			case mode == "listerror":
				fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"database is locked"}}`+"\n", request.ID)
				out.Flush()
			case mode == "paged" && request.Params.Cursor == "":
				reply(request.ID, `{"tools":[{"name":"first","description":"The first tool, from page one.","inputSchema":{"type":"object"}}],"nextCursor":"page-2"}`)
			case mode == "paged":
				reply(request.ID, `{"tools":[{"name":"second","description":"The second tool, from page two.","inputSchema":{"type":"object"}}]}`)
			default:
				reply(request.ID, `{"tools":`+goodTools+`}`)
			}
		case "tools/call":
			if request.Params.Name == "now" {
				reply(request.ID, `{"content":[{"type":"text","text":"2026-01-01T00:00:00Z"}],"isError":false}`)
			} else {
				reply(request.ID, `{"content":[{"type":"text","text":"query is required, got `+strings.ReplaceAll(string(request.Params.Arguments), `"`, `'`)+`"}],"isError":true}`)
			}
		default:
			fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}`+"\n", request.ID)
			out.Flush()
		}
	}
}

// check runs mcpcheck against the fake server in the given mode.
func check(t *testing.T, mode string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	t.Setenv("MCPCHECK_FAKE_SERVER", mode)
	var out, errs bytes.Buffer
	code = run(append(args, "--", os.Args[0]), &out, &errs)
	return code, out.String(), errs.String()
}

func wantAll(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("missing %q in:\n%s", part, text)
		}
	}
}

func TestGoodServer(t *testing.T) {
	code, out, errs := check(t, "good")
	if code != 0 || errs != "" {
		t.Fatalf("code %d, stderr %q\n%s", code, errs, out)
	}
	wantAll(t, out,
		"fake-notes 1.2.3",
		"protocol 2025-06-18",
		"offers: logging, tools",
		"search_notes",
		"(limit?, query)",
		"now ",
		"2 tools, about",
		"0 errors, 0 warnings",
	)
}

func TestJSONReport(t *testing.T) {
	code, out, _ := check(t, "good", "--json")
	var report Report
	if err := json.Unmarshal([]byte(out), &report); err != nil || code != 0 {
		t.Fatalf("code %d, %v\n%s", code, err, out)
	}
	if report.Server != "fake-notes" || len(report.Tools) != 2 || len(report.Findings) != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	first := report.Tools[0]
	if first.Name != "search_notes" || strings.Join(first.Parameters, ",") != "limit,query" || strings.Join(first.Required, ",") != "query" {
		t.Errorf("unexpected tool: %+v", first)
	}
	if first.Tokens < 40 || report.Tokens != first.Tokens+report.Tools[1].Tokens {
		t.Errorf("token sizes do not add up: %d, %+v", report.Tokens, report.Tools)
	}
	if !strings.Contains(out, `"parameters": []`) {
		t.Errorf("a tool without parameters should list none, not null:\n%s", out)
	}
}

func TestBadDefinitionsAreReported(t *testing.T) {
	code, out, _ := check(t, "bad")
	if code != 1 {
		t.Fatalf("code %d\n%s", code, out)
	}
	wantAll(t, out,
		"error   get weather!: the name must be 1 to 128 characters",
		"warning admin.users.list: the name is valid, but some model APIs",
		`warning run: the description is very short ("Runs it.")`,
		`warning run: parameter "cmd" has no description`,
		`warning run: parameter "cmd" has no type`,
		`warning run: parameter "mode" has no description`,
		`error   run: "target" is required but is not defined in properties`,
		"error   run: another tool has the same name",
		`error   run: inputSchema must have "type": "object"`,
		"warning run: no description",
		"error   nothing: inputSchema is missing",
		"error   (unnamed): the tool has no name",
		"error   (unnamed): inputSchema.properties is not an object",
		"error   (unnamed): inputSchema.required is not a list of names",
		"8 errors, 7 warnings",
	)
	if strings.Contains(out, `parameter "mode" has no type`) || strings.Contains(out, `parameter "ok"`) {
		t.Errorf("an enum is a type, and a boolean schema has nothing to describe:\n%s", out)
	}
}

func TestStrictFailsOnWarnings(t *testing.T) {
	if code, out, _ := check(t, "empty"); code != 0 || !strings.Contains(out, "the server lists no tools") {
		t.Fatalf("code %d\n%s", code, out)
	}
	if code, _, _ := check(t, "empty", "--strict"); code != 1 {
		t.Fatalf("--strict should fail on a warning, got %d", code)
	}
}

func TestPagesAreFollowed(t *testing.T) {
	code, out, _ := check(t, "paged")
	if code != 0 {
		t.Fatalf("code %d\n%s", code, out)
	}
	wantAll(t, out, "first", "second", "2 tools")
}

func TestServerWithoutTools(t *testing.T) {
	code, out, _ := check(t, "notools")
	if code != 0 {
		t.Fatalf("code %d\n%s", code, out)
	}
	wantAll(t, out, "(unnamed server)", "offers: prompts", "does not declare the tools capability", "did not give its name", "0 errors, 2 warnings")
}

func TestNotificationsAndServerRequestsAreHandled(t *testing.T) {
	code, out, errs := check(t, "chatty")
	if code != 0 || errs != "" {
		t.Fatalf("code %d, stderr %q\n%s", code, errs, out)
	}
	wantAll(t, out, "fake-notes", "2 tools")
}

func TestCallingATool(t *testing.T) {
	code, out, _ := check(t, "good", "--call", "now")
	if code != 0 {
		t.Fatalf("code %d\n%s", code, out)
	}
	wantAll(t, out, "call answered in", `"text": "2026-01-01T00:00:00Z"`)

	code, out, _ = check(t, "good", "--call", "search_notes", "--args", `{"limit": 3}`)
	if code != 1 {
		t.Fatalf("a call that returns isError should fail, got %d", code)
	}
	wantAll(t, out, "query is required, got {'limit':3}", "error   search_notes: the call returned isError: true")

	code, _, errs := check(t, "good", "--call", "missing")
	if code != 1 || !strings.Contains(errs, `no tool named "missing"`) {
		t.Fatalf("code %d, stderr %q", code, errs)
	}
}

func TestServerProblemsAreExplained(t *testing.T) {
	cases := []struct {
		mode string
		args []string
		want string
	}{
		{"noisy", nil, `not JSON to standard output: "Server listening on stdio..." (logs belong on standard error)`},
		{"silent", []string{"--timeout", "200ms"}, "no answer to initialize within 200ms"},
		{"exit", nil, "the server closed its output before answering initialize"},
		{"listerror", nil, "database is locked (code -32603)"},
	}
	for _, c := range cases {
		code, _, errs := check(t, c.mode, c.args...)
		if code != 1 || !strings.Contains(errs, c.want) {
			t.Errorf("%s: code %d, stderr %q, want %q", c.mode, code, errs, c.want)
		}
	}
}

func TestCommandLine(t *testing.T) {
	var out, errs bytes.Buffer
	if code := run([]string{"--", "/no/such/server-binary"}, &out, &errs); code != 1 || !strings.Contains(errs.String(), "could not start") {
		t.Errorf("missing binary: code %d, %q", code, errs.String())
	}
	for _, args := range [][]string{{}, {"--nope"}, {"--args", "{}", "--", "x"}, {"--call", "t", "--args", "[1]", "--", "x"}, {"--timeout", "soon", "--", "x"}} {
		errs.Reset()
		if code := run(args, &out, &errs); code != 2 || errs.Len() == 0 {
			t.Errorf("%v: code %d, stderr %q", args, code, errs.String())
		}
	}
	out.Reset()
	if code := run([]string{"--version"}, &out, &errs); code != 0 || out.String() != "mcpcheck 0.1.0\n" {
		t.Errorf("version: %d %q", code, out.String())
	}
	out.Reset()
	if code := run([]string{"--help"}, &out, &errs); code != 0 || !strings.Contains(out.String(), "usage: mcpcheck") {
		t.Errorf("help: %d %q", code, out.String())
	}
}

func TestLintAcceptsGoodNames(t *testing.T) {
	for _, name := range []string{"getUser", "DATA_EXPORT_v2", "a", strings.Repeat("x", 64)} {
		_, findings := lint(Tool{Name: name, Description: "A perfectly reasonable description.", InputSchema: json.RawMessage(`{"type":"object"}`)})
		if len(findings) != 0 {
			t.Errorf("%s: unexpected findings %+v", name, findings)
		}
	}
	_, findings := lint(Tool{Name: strings.Repeat("x", 129), Description: strings.Repeat("long ", 300), InputSchema: json.RawMessage(`{"type":"object"}`)})
	if len(findings) != 2 || findings[0].Level != "error" || !strings.Contains(findings[1].Message, "1499 characters") {
		t.Errorf("unexpected findings %+v", findings)
	}
}
