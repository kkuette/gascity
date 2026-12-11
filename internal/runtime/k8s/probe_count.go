package k8s

import (
	"context"
	"io"
	"sync/atomic"

	"github.com/gastownhall/gascity/internal/runtime"
)

// The pod exec is the unit of cost of every question about a session (each one
// starts a runc process in the pod), so the provider counts them, per question
// and per class of caller, and nothing else: no log line per exec. The totals
// are cumulative since the provider was built; a reader takes the difference
// between two readings (the reconciler's end-of-pass trace record carries
// them, see [runtime.ExecCountReporter]).
//
// A count is not a duration. It says which caller pays for the execs, which is
// what the controller's and the API's shares of a pod's exec load cannot be
// told apart by otherwise.

// The questions an exec is counted under. A probe that answers several
// questions at once is counted under the one that started it.
const (
	execQuestionLiveness   = "liveness"
	execQuestionActivity   = "activity"
	execQuestionAttachment = "attachment"
	execQuestionProcess    = "process"
	execQuestionPeek       = "peek"
	execQuestionMeta       = "meta"
	// execQuestionOther is every exec that reaches a session pod through the
	// probe paths and is not one of the questions above: the driving verbs (the
	// keystrokes of a nudge, the activity reads around them) and any exec that
	// carries no tag.
	execQuestionOther = "other"
)

var execQuestions = [...]string{
	execQuestionLiveness,
	execQuestionActivity,
	execQuestionAttachment,
	execQuestionProcess,
	execQuestionPeek,
	execQuestionMeta,
	execQuestionOther,
}

var execClasses = [...]string{runtime.CallerClassDefault, runtime.CallerClassAPI}

// execCounter holds one atomic total per class and question. The zero value is
// ready to use.
type execCounter struct {
	n [len(execClasses)][len(execQuestions)]atomic.Uint64
}

func classIndex(class string) int {
	for i, c := range execClasses {
		if c == class {
			return i
		}
	}
	return 0 // an unknown class is counted as the default one
}

func questionIndex(question string) int {
	for i, q := range execQuestions {
		if q == question {
			return i
		}
	}
	return len(execQuestions) - 1
}

func (c *execCounter) add(class, question string) {
	c.n[classIndex(class)][questionIndex(question)].Add(1)
}

// snapshot returns the totals keyed "class.question", leaving out the ones
// still at zero.
func (c *execCounter) snapshot() map[string]uint64 {
	out := make(map[string]uint64)
	for ci, class := range execClasses {
		for qi, question := range execQuestions {
			if v := c.n[ci][qi].Load(); v > 0 {
				out[class+"."+question] = v
			}
		}
	}
	return out
}

// execTag says on whose behalf an exec runs. It travels in the context of the
// call, so the probe that a caller starts is counted for that caller even when
// it runs detached from it ([Provider.runFlight] keeps the context's values).
type execTag struct{ class, question string }

type execTagKey struct{}

// execContext returns a context for a call made by a caller of class class
// that asks question.
func execContext(class, question string) context.Context {
	return context.WithValue(context.Background(), execTagKey{}, execTag{class: class, question: question})
}

// withExecQuestion keeps the class of ctx and replaces its question.
func withExecQuestion(ctx context.Context, question string) context.Context {
	tag, _ := ctx.Value(execTagKey{}).(execTag)
	return context.WithValue(ctx, execTagKey{}, execTag{class: tag.class, question: question})
}

// execInSession is the one place a probe path runs a command in a session
// pod's agent container, and so the one place the execs are counted. A command
// whose context carries no tag is counted as the default class and the "other"
// question. Start-up, staging and relaunch do not come through here: they are
// not questions about a session.
func (p *Provider) execInSession(ctx context.Context, pod string, argv []string, stdin io.Reader) (string, error) {
	tag, _ := ctx.Value(execTagKey{}).(execTag)
	if tag.question == "" {
		tag.question = execQuestionOther
	}
	p.execs.add(tag.class, tag.question)
	return p.ops.execInPod(ctx, pod, "agent", argv, stdin)
}

// ExecCounts implements [runtime.ExecCountReporter]: the cumulative number of
// pod execs the provider ran for questions about sessions, keyed
// "class.question" ("api.liveness", "default.peek", ...). A key with no exec
// yet is left out.
func (p *Provider) ExecCounts() map[string]uint64 {
	return p.execs.snapshot()
}
