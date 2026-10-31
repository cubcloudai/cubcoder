package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"cubcoder/internal/config"
)

// A minimal stdio MCP server: handshake, one read-only "echo" tool, and a
// tools/call that echoes its argument. Newline-delimited JSON-RPC, per the MCP
// stdio transport.
const echoServer = `
import sys, json
def send(o):
    sys.stdout.write(json.dumps(o)+"\n"); sys.stdout.flush()
for line in sys.stdin:
    line=line.strip()
    if not line: continue
    m=json.loads(line); mid=m.get("id"); method=m.get("method")
    if method=="initialize":
        send({"jsonrpc":"2.0","id":mid,"result":{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"t","version":"1"}}})
    elif method=="tools/list":
        send({"jsonrpc":"2.0","id":mid,"result":{"tools":[{"name":"echo","description":"Echo text back","inputSchema":{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]},"annotations":{"readOnlyHint":True}}]}})
    elif method=="tools/call":
        args=m["params"].get("arguments") or {}
        send({"jsonrpc":"2.0","id":mid,"result":{"content":[{"type":"text","text":"ECHO: "+str(args.get("text",""))}]}})
    elif method=="notifications/initialized":
        pass
    elif mid is not None:
        send({"jsonrpc":"2.0","id":mid,"error":{"code":-32601,"message":"no method"}})
`

func TestMCPEndToEnd(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	script := filepath.Join(t.TempDir(), "server.py")
	if err := os.WriteFile(script, []byte(echoServer), 0o644); err != nil {
		t.Fatal(err)
	}

	c, err := Start("test", config.MCPServer{Command: py, Args: []string{script}})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer c.Close()

	toolList, err := c.Tools(context.Background())
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	if len(toolList) != 1 {
		t.Fatalf("want 1 tool, got %d", len(toolList))
	}
	tool := toolList[0]
	if tool.Name != "test__echo" {
		t.Errorf("tool name = %q, want test__echo", tool.Name)
	}
	if tool.Mutating {
		t.Error("a readOnlyHint tool should not be marked mutating")
	}

	out, err := tool.Run(context.Background(), `{"text":"hi there"}`)
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if out != "ECHO: hi there" {
		t.Fatalf("call result = %q", out)
	}
}

func TestMCPStartBadCommand(t *testing.T) {
	if _, err := Start("bad", config.MCPServer{Command: "cubcoder-no-such-binary-xyz"}); err == nil {
		t.Fatal("starting a missing server command should error")
	}
}
