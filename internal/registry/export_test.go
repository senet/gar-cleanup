package registry

import "time"

// SetPollInterval makes tests wait less between checks on a deletion.
func (c *GARClient) SetPollInterval(d time.Duration) {
	c.pollInterval, c.maxPollInterval = d, d
}
