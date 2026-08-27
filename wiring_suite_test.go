package harness_test

import (
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/webhookrelay/agent-server-harness/harnesstest"
)

// The generic conformance suite from harnesstest, run against the real
// assembly: every tool well-formed, every one refused under an empty grant,
// unknown tools survivable. The webhookrelay-specific partition assertions
// stay in wiring_smoke_test.go; this proves the assembly against the rules
// any harness kit must satisfy.
func TestKitConformance(t *testing.T) {
	kit, _ := fullKit(t)
	suite.Run(t, &harnesstest.KitSuite{Kit: kit})
}

// The loop conformance suite needs no host wiring at all; running it here
// pins the session invariants this repo's tools rely on.
func TestLoopConformance(t *testing.T) {
	suite.Run(t, &harnesstest.LoopSuite{})
}
