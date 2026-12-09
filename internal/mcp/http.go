package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxMCPHTTPBodyBytes = 8 * 1024 * 1024

// startHTTP prepares the Streamable HTTP/SSE transport state.
func (c *Conn) startHTTP() error {
	if c.cfg.URL == "" {
		return fmt.Errorf("http transport needs url")
	}
	u, err := url.Parse(c.cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("http transport requires valid http(s) url: %q", c.cfg.URL)
	}
	return nil
}

func sameMCPOrigin(a, b *url.URL) bool {
	if a == nil || b == nil || !strings.EqualFold(a.Scheme, b.Scheme) || !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if strings.EqualFold(u.Scheme, "https") {
			return "443"
		}
		return "80"
	}
	return port(a) == port(b)
}

// httpWrite POSTs a JSON-RPC message and parses either a JSON response or
// an SSE stream (data: lines).
func (c *Conn) httpWrite(parent context.Context, reqID int64, body []byte, expectReply bool) error {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range c.cfg.Headers {
		req.Header.Set(k, v)
	}
	c.mu.Lock()
	sid := c.sessionID
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	client := &http.Client{
		Timeout: callTimeout + 5*time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if len(via) > 0 && !sameMCPOrigin(req.URL, via[0].URL) {
				for key := range c.cfg.Headers {
					req.Header.Del(key)
				}
				req.Header.Del("Mcp-Session-Id")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if newSID := resp.Header.Get("Mcp-Session-Id"); newSID != "" {
		c.mu.Lock()
		c.sessionID = newSID
		c.mu.Unlock()
	}
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	if !expectReply && (resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent) {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}

	ct := resp.Header.Get("Content-Type")
	var delivered bool
	if strings.Contains(strings.ToLower(ct), "text/event-stream") {
		delivered, err = c.readSSEResponse(resp.Body, reqID)
	} else {
		delivered, err = c.readJSONResponse(resp.Body, reqID)
	}
	if err != nil {
		return err
	}
	if expectReply && !delivered {
		return fmt.Errorf("mcp: http response did not include result for rpc id %d", reqID)
	}
	return nil
}

func (c *Conn) deliverPending(id int64, res json.RawMessage, rpcErr *RPCError) bool {
	c.pendMu.Lock()
	ch, ok := c.pending[id]
	if ok {
		delete(c.pending, id)
	}
	c.pendMu.Unlock()
	if ok {
		ch <- rpcResult{result: res, err: rpcErr}
	}
	return ok
}

func (c *Conn) readJSONResponse(r io.Reader, reqID int64) (bool, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxMCPHTTPBodyBytes+1))
	if err != nil {
		return false, err
	}
	if len(raw) > maxMCPHTTPBodyBytes {
		return false, fmt.Errorf("mcp: http response exceeds %d-byte limit", maxMCPHTTPBodyBytes)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false, nil
	}
	var msg struct {
		ID     *int64          `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  *RPCError       `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		return false, err
	}
	if msg.Method != "" || msg.ID == nil {
		return false, nil
	}
	if c.deliverPending(*msg.ID, msg.Result, msg.Error) {
		return *msg.ID == reqID, nil
	}
	return false, nil
}

func (c *Conn) readSSEResponse(r io.Reader, reqID int64) (bool, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var dataBuf bytes.Buffer
	flush := func() (matched bool, done bool) {
		if dataBuf.Len() == 0 {
			return false, false
		}
		payload := strings.TrimSpace(dataBuf.String())
		dataBuf.Reset()
		if payload == "[DONE]" {
			return false, true
		}
		var msg struct {
			ID     *int64          `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
			Error  *RPCError       `json:"error"`
		}
		if json.Unmarshal([]byte(payload), &msg) != nil || msg.Method != "" || msg.ID == nil {
			return false, false
		}
		if c.deliverPending(*msg.ID, msg.Result, msg.Error) && *msg.ID == reqID {
			return true, true
		}
		return false, false
	}
	firstLine := true
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		if firstLine {
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
			firstLine = false
		}
		if line == "" {
			if matched, done := flush(); done {
				return matched, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			part := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
			addLen := len(part)
			if dataBuf.Len() > 0 {
				addLen++
			}
			if dataBuf.Len()+addLen > maxMCPHTTPBodyBytes {
				return false, fmt.Errorf("mcp: sse event exceeds %d-byte limit", maxMCPHTTPBodyBytes)
			}
			if dataBuf.Len() > 0 {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(part)
		}
	}
	if err := sc.Err(); err != nil {
		return false, err
	}
	matched, _ := flush()
	return matched, nil
}
