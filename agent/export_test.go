package agent

import "github.com/sudosylabs/execenv/internal/gen/execenv/guest/v1/guestv1connect"

func WrapWireForTest(c *Client, wrap func(guestv1connect.AgentServiceClient) guestv1connect.AgentServiceClient) {
	c.agent = wrap(c.agent)
}
