package ask

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	harness "github.com/webhookrelay/agent-server-harness"
	"github.com/webhookrelay/agent-server-harness/harnesstest"
)

const recreate = `{"question":"Rename the bucket or replace it?","options":[
  {"label":"Rename it","description":"Same bucket and URL, new name."},
  {"label":"Delete and create a new one","description":"The old URL stops working."}]}`

func kit(t *testing.T, o Options) *harness.Kit {
	t.Helper()
	k, err := harness.NewKit(Tools(o))
	require.NoError(t, err)
	return k
}

var grant = harness.Advisor.Plus(harness.Need(Domain, harness.Run))

func TestAskHandsTheQuestionToTheHostAndReturnsTheAnswer(t *testing.T) {
	var got Question
	var gotCall harness.Call
	k := kit(t, Options{Ask: func(_ context.Context, call harness.Call, q Question) (Answer, error) {
		got, gotCall = q, call
		return Answer{Outcome: Answered, Choice: "Rename it"}, nil
	}})
	out := k.Run(context.Background(), harness.Call{Tool: Name, Args: json.RawMessage(recreate), Grant: grant, CallID: "c1", TurnID: "t1"})
	require.False(t, out.Failed, out.Body)
	assert.Equal(t, "Rename the bucket or replace it?", got.Text)
	require.Len(t, got.Options, 2)
	assert.Equal(t, "c1", gotCall.CallID, "the host needs the call id to correlate the question")
	assert.Nil(t, gotCall.Args, "the call trace carries no arguments")
	assert.Contains(t, out.Body, `The user chose "Rename it"`)
	assert.Contains(t, out.Label, "Rename it")
}

func TestAskRejectsMalformedQuestionsWithoutBotheringTheUser(t *testing.T) {
	asked := false
	k := kit(t, Options{Ask: func(context.Context, harness.Call, Question) (Answer, error) {
		asked = true
		return Answer{}, nil
	}})
	for name, args := range map[string]string{
		"no question":   `{"options":[{"label":"a"},{"label":"b"}]}`,
		"one option":    `{"question":"q?","options":[{"label":"a"}]}`,
		"five options":  `{"question":"q?","options":[{"label":"a"},{"label":"b"},{"label":"c"},{"label":"d"},{"label":"e"}]}`,
		"blank label":   `{"question":"q?","options":[{"label":" "},{"label":"b"}]}`,
		"duplicate":     `{"question":"q?","options":[{"label":"Yes"},{"label":"yes"}]}`,
		"not an object": `"hello"`,
	} {
		out := k.Run(context.Background(), harness.Call{Tool: Name, Args: json.RawMessage(args), Grant: grant})
		assert.True(t, out.Failed, name)
	}
	assert.False(t, asked)
}

func TestAskNeedsItsScope(t *testing.T) {
	out := kit(t, Options{}).Run(context.Background(), harness.Call{Tool: Name, Args: json.RawMessage(recreate), Grant: harness.Advisor})
	assert.True(t, out.Refused)
	assert.Equal(t, harness.Need(Domain, harness.Run), out.Missing)
}

func TestNoAnswerTellsTheModelNotToGuess(t *testing.T) {
	k := kit(t, Options{Ask: func(context.Context, harness.Call, Question) (Answer, error) {
		return Answer{Outcome: Expired}, nil
	}})
	out := k.Run(context.Background(), harness.Call{Tool: Name, Args: json.RawMessage(recreate), Grant: grant})
	assert.False(t, out.Failed)
	assert.Contains(t, out.Body, "did not answer")
	assert.Contains(t, out.Body, "Do not guess")
}

func TestAStoppedTurnWithdrawsTheQuestion(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	k := kit(t, Options{Ask: func(ctx context.Context, _ harness.Call, _ Question) (Answer, error) {
		cancel()
		<-ctx.Done()
		return Answer{}, ctx.Err()
	}})
	out := k.Run(ctx, harness.Call{Tool: Name, Args: json.RawMessage(recreate), Grant: grant})
	assert.Contains(t, out.Body, "withdrawn")
}

func TestAHostFailureIsAProblemNotAnAnswer(t *testing.T) {
	k := kit(t, Options{Ask: func(context.Context, harness.Call, Question) (Answer, error) {
		return Answer{}, errors.New("store down")
	}})
	out := k.Run(context.Background(), harness.Call{Tool: Name, Args: json.RawMessage(recreate), Grant: grant})
	assert.True(t, out.Failed)
	assert.Contains(t, out.Body, "Could not reach the user")
}

func TestCheckAcceptsOnlyWhatWasOffered(t *testing.T) {
	q, err := Question{Text: "Which?", Options: []Option{{Label: "Rename it"}, {Label: "Replace it"}}}.Normalize()
	require.NoError(t, err)

	a, err := q.Check(Answer{Choice: " rename IT "})
	require.NoError(t, err)
	assert.Equal(t, Answer{Outcome: Answered, Choice: "Rename it"}, a, "a choice comes back exactly as offered")

	_, err = q.Check(Answer{Choice: "Delete everything"})
	assert.ErrorIs(t, err, ErrInvalidAnswer)
	_, err = q.Check(Answer{Text: "do whatever"})
	assert.ErrorIs(t, err, ErrInvalidAnswer, "free text needs allow_text")
	_, err = q.Check(Answer{})
	assert.ErrorIs(t, err, ErrInvalidAnswer)

	q.AllowText = true
	a, err = q.Check(Answer{Text: "rename, and update the NX rule"})
	require.NoError(t, err)
	assert.Equal(t, "rename, and update the NX rule", a.Text)

	a, err = q.Check(Answer{Outcome: Expired, Choice: "Rename it"})
	require.NoError(t, err)
	assert.Equal(t, Answer{Outcome: Expired}, a, "no answer carries no choice")
}

// The tool waits on a human, so the assembly exempts it from the machine
// time limit; everything else keeps it.
func TestAskSurvivesLimitDurationWhenExempted(t *testing.T) {
	k := kit(t, Options{Ask: func(ctx context.Context, _ harness.Call, _ Question) (Answer, error) {
		select {
		case <-ctx.Done():
			return Answer{}, ctx.Err()
		case <-time.After(50 * time.Millisecond):
			return Answer{Outcome: Answered, Choice: "Rename it"}, nil
		}
	}}).Guarded(harness.Except(harness.LimitDuration(5*time.Millisecond), Name))
	out := k.Run(context.Background(), harness.Call{Tool: Name, Args: json.RawMessage(recreate), Grant: grant})
	assert.Contains(t, out.Body, "Rename it")
}

func TestKitSuite(t *testing.T) {
	suite.Run(t, &harnesstest.KitSuite{
		Kit:    kit(t, Options{}),
		Grants: map[string]harness.Grant{"advisor": harness.Advisor, "asking": grant},
		Expect: map[string][]string{"advisor": nil, "asking": {Name}},
	})
}
