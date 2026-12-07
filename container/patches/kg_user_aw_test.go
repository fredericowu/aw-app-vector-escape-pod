package wirepod_ttr

import (
	"testing"

	"github.com/kercre123/wire-pod/chipper/pkg/vars"
)

func TestAwSessionUser(t *testing.T) {
	vars.UpdateConfig(func(c *vars.APIConfig) { c.Knowledge.Provider = "custom" })
	if got := awSessionUser(" 00e20145 "); got != "vector-00e20145" {
		t.Errorf("custom provider: got %q", got)
	}
	if got := awSessionUser(" "); got != "" {
		t.Errorf("empty ESN must send no user, got %q", got)
	}
	vars.UpdateConfig(func(c *vars.APIConfig) { c.Knowledge.Provider = "openai" })
	if got := awSessionUser("00e20145"); got != "" {
		t.Errorf("non-custom provider must not send user, got %q", got)
	}
}
