package wirepod_ttr

import (
	"testing"

	"github.com/kercre123/wire-pod/chipper/pkg/vars"
	"github.com/sashabaranov/go-openai"
)

func setKG(provider string, save bool) {
	vars.UpdateConfig(func(c *vars.APIConfig) {
		c.Knowledge.Provider, c.Knowledge.SaveChat, c.Knowledge.Model = provider, save, "agent/vector"
	})
}

func TestAwSessionUser(t *testing.T) {
	setKG("custom", true)
	if got := awSessionUser(" 00e20145 "); got != "vector-00e20145" {
		t.Errorf("custom provider: got %q", got)
	}
	if got := awSessionUser(" "); got != "" {
		t.Errorf("empty ESN must send no user, got %q", got)
	}
	setKG("custom", false)
	if got := awSessionUser("00e20145"); got != "" {
		t.Errorf("save_chat off must send no user, got %q", got)
	}
	setKG("openai", true)
	if got := awSessionUser("00e20145"); got != "" {
		t.Errorf("non-custom provider must not send user, got %q", got)
	}
}

// With save_chat on, wire-pod's own history is still replayed next to the user key.
func TestCreateAIReqKeepsHistoryAndSendsUser(t *testing.T) {
	vars.ClearRememberedChats()
	setKG("custom", true)
	Remember(openai.ChatCompletionMessage{Role: "user", Content: "my name is Bob"},
		openai.ChatCompletionMessage{Role: "assistant", Content: "hi Bob"}, "00e20145")
	req := CreateAIReq("what is my name", "00e20145", false, true)
	if req.User != "vector-00e20145" {
		t.Errorf("User = %q", req.User)
	}
	if len(req.Messages) != 4 { // system + 2 remembered + new user
		t.Errorf("want 4 messages, got %d", len(req.Messages))
	}
	setKG("custom", false)
	if r := CreateAIReq("x", "00e20145", false, true); r.User != "" || len(r.Messages) != 2 {
		t.Errorf("save_chat off: user=%q msgs=%d", r.User, len(r.Messages))
	}
	vars.ClearRememberedChats()
}
