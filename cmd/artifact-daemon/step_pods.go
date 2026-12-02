package main

import (
	"context"
	"fmt"
)

// StepPods is the sweeper's view of the step pods on this node;
// outputplane.NodePods is the in-cluster one.
type StepPods interface {
	// Present returns the handles of this node's step pods whose Pod object
	// is still on the node, terminal or not: a container of each may still
	// read its inputs or write its outputs under steps/<handle>, or the step
	// finished and the later steps of its build still read them.
	Present(ctx context.Context) (map[string]struct{}, error)
}

// ProbeStepPods lists the view once so a daemon that cannot read its node's
// step pods says so at startup instead of sparing every step directory forever.
func ProbeStepPods(ctx context.Context, pods StepPods) error {
	if _, err := pods.Present(ctx); err != nil {
		return fmt.Errorf("the sweeper cannot read this node's step pods: %w", err)
	}
	return nil
}
