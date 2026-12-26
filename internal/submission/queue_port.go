package submission

import "context"

type taskPublisher interface {
	Publish(context.Context, int64, []byte) (string, error)
}

// MessageAcker acknowledges a processed queue message.
//
// It is exported because the app package's judge-agent loop consumes this
// submission-owned callback contract.
type MessageAcker interface {
	Ack(context.Context, string) error
}
