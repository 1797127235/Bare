package proxy

import (
	"testing"

	"github.com/1797127235/bare/packages/config"
)

func TestVisible(t *testing.T) {
	cases := []struct {
		name string
		pol  *config.Policy
		tool string
		want bool
	}{
		{"nil policy", nil, "echo:echo", true},
		{"empty policy", &config.Policy{}, "echo:echo", true},
		{"deny hides", &config.Policy{Deny: []string{"echo:echo"}}, "echo:echo", false},
		{"deny glob hides server", &config.Policy{Deny: []string{"echo:*"}}, "echo:add", false},
		{"arg-scoped deny stays visible", &config.Policy{Rules: []config.PolicyRule{{Tool: "echo:echo", Decision: "deny", Args: map[string]string{"message": "bad"}}}}, "echo:echo", true},
		{"allow-list restricts", &config.Policy{Allow: []string{"echo:add"}}, "echo:echo", false},
		{"allow-list keeps allowed", &config.Policy{Allow: []string{"echo:add"}}, "echo:add", true},
		{"allow-list keeps ask", &config.Policy{Allow: []string{"echo:add"}, Ask: []string{"echo:echo"}}, "echo:echo", true},
		{"deny beats allow-list", &config.Policy{Allow: []string{"echo:*"}, Deny: []string{"echo:echo"}}, "echo:echo", false},
	}
	for _, c := range cases {
		if got := Visible(c.pol, c.tool); got != c.want {
			t.Errorf("%s: Visible(%s) = %v, want %v", c.name, c.tool, got, c.want)
		}
	}
}
