package sentry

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
