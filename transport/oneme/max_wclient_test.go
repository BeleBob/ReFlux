package oneme

import "testing"

// A request before the client connected used to write into a nil websocket
// and take the process down (the mobile share-link test found it: a MAX
// carrier that cannot reach its server crashed the exit instead of failing).
func TestMaxClientInvokeBeforeConnect(t *testing.T) {
	c := NewMaxClient()
	if _, err := c.invoke(6, map[string]interface{}{}); err == nil {
		t.Fatal("invoke on a client that never connected returned no error")
	}
	if err := c.LoginByToken("token"); err == nil {
		t.Fatal("a login through a client that never connected returned no error")
	}
}
