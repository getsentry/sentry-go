package sentry

import (
	"fmt"
	"reflect"
	"slices"
)

const (
	MechanismTypeGeneric string = "generic"
	MechanismTypeChained string = "chained"
	MechanismTypeUnwrap  string = "unwrap"
	MechanismSourceCause string = "cause"
)

type visited struct {
	ptrs map[uintptr]struct{}
	msgs map[string]struct{}
}

func (v *visited) seenError(err error) bool {
	t := reflect.ValueOf(err)
	if t.Kind() == reflect.Pointer && !t.IsNil() {
		ptr := t.Pointer()
		if _, ok := v.ptrs[ptr]; ok {
			return true
		}
		v.ptrs[ptr] = struct{}{}
		return false
	}

	key := t.String() + err.Error()
	if _, ok := v.msgs[key]; ok {
		return true
	}
	v.msgs[key] = struct{}{}
	return false
}

func convertErrorToExceptions(err error, maxErrorDepth int) []Exception {
	var exceptions []Exception
	vis := &visited{
		ptrs: make(map[uintptr]struct{}),
		msgs: make(map[string]struct{}),
	}
	convertErrorDFS(err, &exceptions, nil, "", vis, maxErrorDepth, 0)

	// For a single exception the chain-link fields (ExceptionID, ParentID,
	// Source, IsExceptionGroup) are irrelevant, so replace the DFS-generated
	// mechanism with a clean default that carries only type and handled.
	if len(exceptions) == 1 {
		exceptions[0].Mechanism = &Mechanism{
			Type:    MechanismTypeGeneric,
			Handled: new(true),
		}
	}

	slices.Reverse(exceptions)

	// Add a trace of the current stack to the top level(outermost) error in a chain if
	// it doesn't have a stack trace yet.
	// We only add to the most recent error to avoid duplication and because the
	// current stack is most likely unrelated to errors deeper in the chain.
	if len(exceptions) > 0 && exceptions[len(exceptions)-1].Stacktrace == nil {
		exceptions[len(exceptions)-1].Stacktrace = NewStacktrace()
	}

	return exceptions
}

func convertErrorDFS(err error, exceptions *[]Exception, parentID *int, source string, visited *visited, maxErrorDepth int, currentDepth int) {
	if err == nil {
		return
	}

	if visited.seenError(err) {
		return
	}

	_, isExceptionGroup := err.(interface{ Unwrap() []error })

	exception := Exception{
		Value:      err.Error(),
		Type:       reflect.TypeOf(err).String(),
		Stacktrace: extractStacktrace(err),
	}

	currentID := len(*exceptions)

	var mechanismType string

	if parentID == nil {
		mechanismType = MechanismTypeGeneric
		source = ""
	} else {
		mechanismType = MechanismTypeChained
	}

	mechanism := &Mechanism{
		Type:             mechanismType,
		ExceptionID:      currentID,
		ParentID:         parentID,
		Source:           source,
		IsExceptionGroup: isExceptionGroup,
	}
	if parentID == nil {
		mechanism.Handled = new(true)
	}
	exception.Mechanism = mechanism

	*exceptions = append(*exceptions, exception)

	if maxErrorDepth >= 0 && currentDepth+1 >= maxErrorDepth {
		return
	}

	switch v := err.(type) {
	case interface{ Unwrap() []error }:
		unwrapped := v.Unwrap()
		for i := range unwrapped {
			if unwrapped[i] != nil {
				childSource := fmt.Sprintf("errors[%d]", i)
				convertErrorDFS(unwrapped[i], exceptions, &currentID, childSource, visited, maxErrorDepth, currentDepth+1)
			}
		}
	case interface{ Unwrap() error }:
		unwrapped := v.Unwrap()
		if unwrapped != nil {
			convertErrorDFS(unwrapped, exceptions, &currentID, MechanismTypeUnwrap, visited, maxErrorDepth, currentDepth+1)
		}
	case interface{ Cause() error }:
		cause := v.Cause()
		if cause != nil {
			convertErrorDFS(cause, exceptions, &currentID, MechanismSourceCause, visited, maxErrorDepth, currentDepth+1)
		}
	}
}

// applyMechanism sets mechanism on the outermost exception of the event. The
// fields linking the exception chain are kept from the existing mechanism, if
// any.
func (e *Event) applyMechanism(mechanism *Mechanism) {
	if mechanism == nil || len(e.Exception) == 0 {
		return
	}

	exception := &e.Exception[len(e.Exception)-1]
	m := Mechanism{
		Type: mechanism.Type,
	}
	if mechanism.Handled != nil {
		m.Handled = new(*mechanism.Handled)
	}

	if existing := exception.Mechanism; existing != nil {
		m.ExceptionID = existing.ExceptionID
		m.ParentID = existing.ParentID
		m.Source = existing.Source
		m.IsExceptionGroup = existing.IsExceptionGroup
		if m.Type == "" {
			m.Type = existing.Type
		}
	}
	if m.Type == "" {
		m.Type = MechanismTypeGeneric
	}

	exception.Mechanism = &m
}
