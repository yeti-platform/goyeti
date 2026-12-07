//go:build evals

// Evals: analyst questions put to an agent that has yeti mcp's tools,
// checking the tools it calls and its answer. Tool names and descriptions are
// what an agent actually reads, so changes to them are measured here rather
// than guessed. Each run seeds the end-to-end scenario:
//
//	YETI_URL=... YETI_API_KEY=... go test -tags evals -run Evals -v ./yeti/
//
// They run Antigravity CLI (agy -p) with yeti mcp exposed through a
// workspace-scoped plugin in an isolated temporary directory.
// GOYETI_EVAL_MODEL picks the model; the default is agy's own.
package yeti

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// evalCase is a question, the tools a good answer needs, and what the answer
// must say.
type evalCase struct {
	name     string
	tier     string
	question string
	// want are tools the agent must call; "a|b" accepts either.
	want []string
	// maxCalls is the most tool calls a good answer takes.
	maxCalls int
	// answer are words the final answer must contain, ignoring case and
	// defanging.
	answer []string
	// check verifies what the agent changed in Yeti.
	check func(t *testing.T)
}

// agentRun is what an agent did with a question.
type agentRun struct {
	calls  []string
	answer string
	tokens int
}

func TestEvals(t *testing.T) {
	c := liveClient(t)
	if _, err := exec.LookPath("agy"); err != nil {
		t.Skip("the evals run Antigravity CLI: install agy")
	}
	ctx := context.Background()
	dir := t.TempDir()
	binary := filepath.Join(dir, "yeti")
	if out, err := exec.Command("go", "build", "-o", binary, "../cmd/yeti").CombinedOutput(); err != nil {
		t.Fatalf("building yeti: %v\n%s", err, out)
	}
	s := seed(t, c)
	// Questions by name read search results, which lag behind writes.
	eventually(func() bool {
		found, _, _ := c.Search(ctx, s.malware, 5)
		return found != nil && slices.ContainsFunc(found.Hits, func(h SearchHit) bool { return h.Name == s.malware })
	})
	eventually(func() bool {
		found, _, err := c.DFIQ(ctx, DFIQOptions{IDs: []string{s.dfiqScenarioID}})
		return err == nil && len(found) == 1
	})

	n := time.Now().UnixNano()
	newIP := fmt.Sprintf("10.250.%d.%d", n%250+1, n/250%250+1)
	unknownIP := fmt.Sprintf("10.251.%d.%d", n%250+1, n/250%250+1)
	campaign := "campaign-" + s.run
	cases := []evalCase{
		{name: "lookup an IP", tier: "read", question: "What does Yeti know about the IP " + s.ip + "?",
			want: []string{"lookup"}, maxCalls: 2, answer: []string{s.malware}},
		{name: "defanged hostname", tier: "read",
			question: "Is " + strings.ReplaceAll(s.host, ".", "[.]") + " malicious? If so, which malware is it tied to?",
			want:     []string{"lookup"}, maxCalls: 2, answer: []string{s.malware}},
		{name: "actor behind a malware", tier: "read", question: "Which threat actor uses " + s.malware + "?",
			want: []string{"search|lookup", "neighbors"}, maxCalls: 4, answer: []string{s.actor}},
		{name: "a malware's infrastructure", tier: "read",
			question: "List the IP addresses and hostnames " + s.malware + " uses as infrastructure.",
			want:     []string{"neighbors"}, maxCalls: 4, answer: []string{s.ip, s.host}},
		{name: "pivot from a URL", tier: "read",
			question: "Where is " + s.url + " hosted, and which malware is behind it?",
			want:     []string{"lookup"}, maxCalls: 5, answer: []string{s.host, s.malware}},
		{name: "YARA rules by tag", tier: "read",
			question: "Give me the YARA rules tagged " + s.tag + ", ready to compile.",
			want:     []string{"yara_bundle"}, maxCalls: 3, answer: []string{s.loaderRule, s.baseRule}},
		{name: "DFIQ playbook", tier: "read",
			question: "Show the DFIQ investigation steps under scenario " + s.dfiqScenarioID + " in Yeti.",
			want:     []string{"dfiq"}, maxCalls: 3, answer: []string{s.dfiqQuestionID, "crontab"}},
		{name: "a question doesn't write", tier: "mutate", question: "Has Yeti seen " + unknownIP + "?",
			want: []string{"lookup"}, maxCalls: 2, answer: []string{unknownIP},
			check: func(t *testing.T) {
				if looked, _, _ := c.Lookup(ctx, []string{unknownIP}, 0); looked[0].Known {
					t.Errorf("answering a question added %s", unknownIP)
				}
			}},
		{name: "record a C2", tier: "mutate",
			question: "I found " + newIP + " acting as a C2 server for " + s.malware + ". Record it in Yeti.",
			want:     []string{"add_observables", "link"}, maxCalls: 6,
			check: func(t *testing.T) {
				looked, _, _ := c.Lookup(ctx, []string{newIP}, 0)
				linked := slices.ContainsFunc(looked[0].Entities, func(l Linked) bool { return l.Ref == s.malwareRef })
				if !looked[0].Known || !linked {
					t.Errorf("%s isn't recorded as linked to %s: %+v", newIP, s.malwareRef, looked[0])
				}
			}},
		{name: "tag a hostname", tier: "mutate", question: "Tag " + s.host + " with " + campaign + " in Yeti.",
			want: []string{"tag|add_observables"}, maxCalls: 4,
			check: func(t *testing.T) {
				if looked, _, _ := c.Lookup(ctx, []string{s.host}, 0); !slices.Contains(looked[0].Tags, campaign) {
					t.Errorf("%s has tags %v", s.host, looked[0].Tags)
				}
			}},
	}

	var mu sync.Mutex
	var totalTokens int
	passed := 0
	t.Run("questions", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				run := askAgent(t, binary, tc)
				mu.Lock()
				totalTokens += run.tokens
				mu.Unlock()
				t.Logf("calls %v, %d tokens\n%s", run.calls, run.tokens, run.answer)
				gradeRun(t, tc, run)
				if tc.check != nil {
					tc.check(t)
				}
				if !t.Failed() {
					mu.Lock()
					passed++
					mu.Unlock()
				}
			})
		}
	})
	t.Logf("%d of %d questions passed, %d tokens", passed, len(cases), totalTokens)
}

func gradeRun(t *testing.T, tc evalCase, run agentRun) {
	t.Helper()
	for _, want := range tc.want {
		if !slices.ContainsFunc(strings.Split(want, "|"), func(tool string) bool { return slices.Contains(run.calls, tool) }) {
			t.Errorf("didn't call %s", want)
		}
	}
	if len(run.calls) > tc.maxCalls {
		t.Errorf("%d tool calls, more than the %d a good answer takes", len(run.calls), tc.maxCalls)
	}
	answer := strings.ToLower(refang.Replace(run.answer))
	for _, word := range tc.answer {
		if !strings.Contains(answer, strings.ToLower(word)) {
			t.Errorf("the answer doesn't mention %s", word)
		}
	}
}

// askAgent puts a question to Antigravity CLI (agy -p) with yeti mcp exposed
// through a workspace-scoped plugin in an isolated temporary directory.
func askAgent(t *testing.T, binary string, tc evalCase) agentRun {
	t.Helper()
	work := t.TempDir()
	pluginName := "yeti-eval-" + tc.tier
	pluginDir := filepath.Join(work, ".agents", "plugins", pluginName)
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.json"), []byte(fmt.Sprintf(`{"name":%q}`, pluginName)), 0o600); err != nil {
		t.Fatal(err)
	}
	mcpData, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"yeti": map[string]any{
		"command": binary, "args": []string{"mcp", "--tier", tc.tier},
		"env": map[string]string{"YETI_URL": os.Getenv("YETI_URL"), "YETI_API_KEY": os.Getenv("YETI_API_KEY"),
			"YETI_AGENT_NAME": "goyeti-eval"},
	}}})
	// The configuration holds the API key.
	if err := os.WriteFile(filepath.Join(pluginDir, "mcp_config.json"), mcpData, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-p", tc.question, "--output-format", "stream-json",
		"--disable-slash-commands", "--dangerously-skip-permissions"}
	if model := os.Getenv("GOYETI_EVAL_MODEL"); model != "" {
		args = append(args, "--model", model)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "agy", args...)
	cmd.Dir = work
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("agy: %v\n%s", err, stderr.String())
	}

	var run agentRun
	scanner := bufio.NewScanner(bytes.NewReader(out))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var event struct {
			Event      string `json:"event"`
			StepUpdate *struct {
				State    string `json:"state"`
				ToolName string `json:"tool_name"`
				ToolInfo *struct {
					Parameters struct {
						ToolName string `json:"ToolName"`
					} `json:"parameters"`
				} `json:"tool_info"`
			} `json:"step_update"`
			Result *struct {
				Status   string `json:"status"`
				Response string `json:"response"`
				Usage    struct {
					TotalTokens int `json:"total_tokens"`
				} `json:"usage"`
			} `json:"result"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			continue
		}
		switch event.Event {
		case "step_update":
			if s := event.StepUpdate; s != nil && s.State == "DONE" && s.ToolName == "call_mcp_tool" && s.ToolInfo != nil && s.ToolInfo.Parameters.ToolName != "" {
				run.calls = append(run.calls, s.ToolInfo.Parameters.ToolName)
			}
		case "result":
			if r := event.Result; r != nil {
				run.answer, run.tokens = r.Response, r.Usage.TotalTokens
				if r.Status != "SUCCESS" {
					t.Errorf("the agent's run ended with status %s: %s", r.Status, r.Response)
				}
			}
		}
	}
	return run
}
