package cephstate

import "github.com/jhoblitt/rgw-go/internal/meta"

// CheckGiven is the check the spec's end makes of the objects it was given.
func (c *Cluster) CheckGiven() { c.checkGiven() }

// CheckHung is the check the spec's end makes of the functions it hung.
func (c *Cluster) CheckHung() { c.checkHung() }

// Empties are the namespaces that the spec's end empties.
func (c *Cluster) Empties() (all []meta.Pool) {
	for at := range c.places.Range {
		all = append(all, at.(meta.Pool)) //nolint:errcheck,forcetypeassert // own stores nothing else
	}
	return all
}
