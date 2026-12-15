package sentry

import (
	"github.com/getsentry/sentry-go/internal/ratelimit"
	"github.com/getsentry/sentry-go/protocol"
)

const feedbackContextKey = "feedback"

// Feedback is user feedback, sent with [CaptureFeedback].
type Feedback struct {
	// Message is the user's feedback. Sentry discards feedback without one.
	Message string
	// ContactEmail and Name identify the user. When empty, Sentry fills them in
	// from the event's user.
	ContactEmail string
	Name         string
	// URL is the page the user was on.
	URL string
	// AssociatedEventID links the feedback to an error event in the same project.
	AssociatedEventID EventID
}

func (f *Feedback) toContext() Context {
	data := Context{"message": f.Message}
	if f.ContactEmail != "" {
		data["contact_email"] = f.ContactEmail
	}
	if f.Name != "" {
		data["name"] = f.Name
	}
	if f.URL != "" {
		data["url"] = f.URL
	}
	if f.AssociatedEventID != "" {
		data["associated_event_id"] = string(f.AssociatedEventID)
	}
	return data
}

// feedbackItem adds the telemetry item methods to a feedback event.
type feedbackItem struct{ *Event }

func (f feedbackItem) GetCategory() ratelimit.Category { return ratelimit.CategoryFeedback }

// ToEnvelope encodes the feedback and its attachments.
func (f feedbackItem) ToEnvelope() (*protocol.Envelope, error) {
	item, err := encodeItem(protocol.EnvelopeItemTypeFeedback, struct {
		*Event
		Type string `json:"type"`
	}{f.Event, "feedback"})
	if err != nil {
		return nil, err
	}
	return f.envelope(item), nil
}
