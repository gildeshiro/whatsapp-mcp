package mcp

import (
	"context"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

func TestHandleCheckNumbersRejectsNonDigits(t *testing.T) {
	request := mcpgo.CallToolRequest{}
	request.Params.Arguments = map[string]any{
		"phones": "5511999999999,not-a-number",
	}

	result, err := (&MCPServer{}).handleCheckNumbers(context.Background(), request)
	if err != nil {
		t.Fatalf("handleCheckNumbers returned a protocol error: %v", err)
	}
	if result == nil || !result.IsError {
		t.Fatalf("handleCheckNumbers accepted a non-digit phone: %#v", result)
	}
}
