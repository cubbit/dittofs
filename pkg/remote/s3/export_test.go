//go:build integration

package s3

import "io"

// setCheckSources sets what the client's capability check waits on and draws
// its namespace from; a nil one keeps the client's own.
func (c *Client) setCheckSources(clk clock, rand io.Reader) {
	if clk != nil {
		c.clock = clk
	}

	if rand != nil {
		c.rand = rand
	}
}

// capIdle keeps at most n of the client's idle connections for reuse, below
// the limit NewClient sizes the idle pool to, so the steady-load row's planted
// twin can show its bound breaking. It is called before the client's first
// request.
func (c *Client) capIdle(n int) {
	c.tr.MaxIdleConnsPerHost = n
	c.tr.MaxIdleConns = n
}
