package main

import "testing"

func TestDeclaredCacheTTL(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"system":[{"cache_control":{"type":"ephemeral","ttl":"1h"}}]}`, "1h"},
		{`{"cache_control":{"type":"ephemeral"}}`, "5m"},
		{`{"tools":[{"cache_control":{"type":"ephemeral","ttl":"5m"}}]}`, "5m"},
		{`{"system":[{"cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"content":[{"cache_control":{"type":"ephemeral"}}]}]}`, "mixed"},
		{`{"messages":[{"content":"example: cache_control ttl 1h"}]}`, ""},
		{`{"cache_control":{"type":"ephemeral","ttl":"5h"}}`, "unknown"},
	} {
		if got := declaredCacheTTL([]byte(tc.body)); got != tc.want {
			t.Errorf("got %q want %q", got, tc.want)
		}
	}
}
