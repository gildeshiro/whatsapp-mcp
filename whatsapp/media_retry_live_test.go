//go:build live

// whatsapp/media_retry_live_test.go
//
// Live, manual test for the media-retry ("download from phone") fallback.
// It drives the RUNNING whatsapp-mcp server over MCP HTTP instead of opening
// a second whatsmeow connection: two clients on the same device session make
// WhatsApp drop one of them ("stream replaced"), which would knock the live
// server offline. So: deploy the new binary first, then run
//
//	WA_LIVE_MCP_URL=http://127.0.0.1:8080/mcp/<MCP_API_KEY> \
//	WA_LIVE_RETRY_MSG=<message id whose media fails with CDN 403> \
//	go test -tags live -count=1 -v -run TestLiveMediaRetry ./whatsapp/
//
// Requires the primary phone to be online. Prints only sizes/status and the
// first line of the transcript (never media content or keys).
package whatsapp

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

func TestLiveMediaRetry(t *testing.T) {
	url, msgID := os.Getenv("WA_LIVE_MCP_URL"), os.Getenv("WA_LIVE_RETRY_MSG")
	if url == "" || msgID == "" {
		t.Skip("WA_LIVE_MCP_URL and WA_LIVE_RETRY_MSG must be set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	cli, err := mcpclient.NewStreamableHttpClient(url)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	defer cli.Close()
	if err := cli.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	init := mcp.InitializeRequest{}
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	init.Params.ClientInfo = mcp.Implementation{Name: "media-retry-live-test", Version: "1"}
	if _, err := cli.Initialize(ctx, init); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	call := func(tool string, args map[string]any) (string, bool) {
		req := mcp.CallToolRequest{}
		req.Params.Name = tool
		req.Params.Arguments = args
		res, err := cli.CallTool(ctx, req)
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		var sb strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(mcp.TextContent); ok {
				sb.WriteString(tc.Text)
			}
		}
		return sb.String(), res.IsError
	}

	started := time.Now()
	out, isErr := call("download_media", map[string]any{"message_id": msgID})
	if isErr {
		t.Fatalf("download_media failed after %s: %s", time.Since(started).Round(time.Millisecond), out)
	}
	m := regexp.MustCompile(`(\d+) bytes written`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("download_media did not report a fresh download: %s", firstLine(out))
	}
	t.Logf("download_media: %s bytes decrypted in %s", m[1], time.Since(started).Round(time.Millisecond))

	out, isErr = call("transcribe_audio_message", map[string]any{"message_id": msgID})
	if isErr {
		t.Fatalf("transcribe_audio_message failed: %s", firstLine(out))
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var first string
	for _, l := range lines[1:] { // lines[0] is the "Transcript of message ..." header
		if s := strings.TrimSpace(l); s != "" {
			first = s
			break
		}
	}
	if first == "" {
		t.Fatalf("empty transcript")
	}
	t.Logf("transcript first line: %s", first)
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
