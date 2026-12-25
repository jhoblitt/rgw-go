package cephsched

import "time"

// HangAfter is cfg with a schedule given up for hung after d without a step.
func HangAfter(cfg Config, d time.Duration) Config {
	cfg.hang = d
	return cfg
}
