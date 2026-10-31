// Package mcp is a minimal Model Context Protocol client over stdio (F14): it
// spawns a configured MCP server, performs the initialize handshake, lists its
// tools, and calls them, exposing each as a cubcoder tool. Messages are
// newline-delimited JSON-RPC 2.0, the MCP stdio transport.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"

	"cubcoder/internal/config"
	"cubcoder/internal/tools"
)

// protocolVersion is the MCP revision cubcoder advertises; servers negotiate
// down if needed.
const protocolVersion = "2024-11-05"

// requestTimeout bounds a single JSON-RPC round trip.
const requestTimeout = 30 * time.Second

// Client is a running MCP server connection.
type Client struct {
	name string
	cmd  *exec.Cmd
	in   io.WriteCloser

	mu      sync.Mutex
	nextID  int
	pending map[int]chan rpcResult
	closed  bool
}

type rpcResult struct {
	result json.RawMessage
	err    *rpcError
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcMessage struct {
	ID     *int            `json:"id,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
	Method string          `json:"method,omitempty"`
}

// Start spawns the server and completes the initialize handshake. On any failure
// the process is killed and an error returned, so a bad server never hangs or
// fails cubcoder's startup (the caller just warns and skips it).
func Start(name string, cfg config.MCPServer) (*Client, error) {
	if cfg.Command == "" {
		return nil, fmt.Errorf("mcp server %q: no command", name)
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	cmd.Env = os.Environ()
	for k, v := range cfg.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Stderr = os.Stderr // server logs pass through to the user
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	c := &Client{name: name, cmd: cmd, in: stdin, pending: map[int]chan rpcResult{}}
	go c.read(stdout)

	if err := c.handshake(); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// read dispatches each JSON-RPC response to its waiting caller; notifications and
// server-initiated requests are ignored (cubcoder uses only client→server calls).
func (c *Client) read(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var m rpcMessage
		if json.Unmarshal(line, &m) != nil || m.ID == nil {
			continue // not a response (notification, or garbage)
		}
		c.mu.Lock()
		ch := c.pending[*m.ID]
		delete(c.pending, *m.ID)
		c.mu.Unlock()
		if ch != nil {
			ch <- rpcResult{result: m.Result, err: m.Error}
		}
	}
	// Stream closed: fail any in-flight callers so they don't block forever.
	c.mu.Lock()
	for id, ch := range c.pending {
		ch <- rpcResult{err: &rpcError{Message: "mcp server closed the connection"}}
		delete(c.pending, id)
	}
	c.mu.Unlock()
}

// call sends a request and waits for its response.
func (c *Client) call(method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("mcp server %q is closed", c.name)
	}
	c.nextID++
	id := c.nextID
	ch := make(chan rpcResult, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	if err := c.write(req); err != nil {
		return nil, err
	}
	select {
	case res := <-ch:
		if res.err != nil {
			return nil, fmt.Errorf("%s", res.err.Message)
		}
		return res.result, nil
	case <-time.After(requestTimeout):
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return nil, fmt.Errorf("mcp server %q timed out on %s", c.name, method)
	}
}

func (c *Client) notify(method string, params any) error {
	req := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		req["params"] = params
	}
	return c.write(req)
}

func (c *Client) write(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.in.Write(append(data, '\n')); err != nil {
		return err
	}
	return nil
}

func (c *Client) handshake() error {
	_, err := c.call("initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "cubcoder", "version": "1"},
	})
	if err != nil {
		return fmt.Errorf("mcp %q initialize: %w", c.name, err)
	}
	return c.notify("notifications/initialized", nil)
}

// Close kills the server process.
func (c *Client) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.mu.Unlock()
	if c.in != nil {
		c.in.Close()
	}
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Kill()
	}
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations struct {
		ReadOnlyHint bool `json:"readOnlyHint"`
	} `json:"annotations"`
}

// Tools lists the server's tools as cubcoder tools, namespaced by the server
// name so two servers can't collide. A tool runs via tools/call (F14).
func (c *Client) Tools(ctx context.Context) ([]*tools.Tool, error) {
	raw, err := c.call("tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var list struct {
		Tools []mcpTool `json:"tools"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("mcp %q tools/list: %w", c.name, err)
	}
	out := make([]*tools.Tool, 0, len(list.Tools))
	for _, t := range list.Tools {
		t := t
		params := t.InputSchema
		if params == nil {
			params = map[string]any{"type": "object"}
		}
		out = append(out, &tools.Tool{
			Name:        c.name + "__" + t.Name,
			Description: t.Description,
			Parameters:  params,
			Mutating:    !t.Annotations.ReadOnlyHint, // unknown => treat as mutating
			Run: func(_ context.Context, args string) (string, error) {
				return c.callTool(t.Name, args)
			},
		})
	}
	return out, nil
}

// callTool invokes one tool and renders its result content as text.
func (c *Client) callTool(name, argsJSON string) (string, error) {
	var arguments any
	if argsJSON != "" {
		_ = json.Unmarshal([]byte(argsJSON), &arguments)
	}
	raw, err := c.call("tools/call", map[string]any{"name": name, "arguments": arguments})
	if err != nil {
		return "", err
	}
	var res struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return string(raw), nil // non-standard shape: hand back the raw result
	}
	var text string
	for _, part := range res.Content {
		if part.Text != "" {
			if text != "" {
				text += "\n"
			}
			text += part.Text
		}
	}
	if res.IsError {
		return "", fmt.Errorf("%s", text)
	}
	if text == "" {
		text = "(no output)"
	}
	return text, nil
}
