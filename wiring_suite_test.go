package harness_test

import (
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/webhookrelay/agent-server-harness/harnesstest"
)

// The loop conformance suite needs no host wiring at all: it pins the session
// invariants every tool in this repo relies on.
//
// Its companion, KitSuite, has to run against a real assembly, and this
// package has none — the root imports no tool group by design (invariant 1).
// It runs in examples/whr-agent instead, against the Webhook Relay kit.
func TestLoopConformance(t *testing.T) {
	suite.Run(t, &harnesstest.LoopSuite{})
}
