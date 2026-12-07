package metrics

import "context"

// Observer receives structured telemetry events from L1/L2/L3 components
// without introducing package coupling back into L0/L1.
type Observer interface {
	RecordSession(SessionEvent)
	RecordTransfer(TransferEvent)
	RecordLifecycle(LifecycleEvent)
	RecordRouting(RoutingEvent)
}

// NopObserver discards all recorded metrics with zero allocations.
type NopObserver struct{}

func (NopObserver) RecordSession(SessionEvent)     {}
func (NopObserver) RecordTransfer(TransferEvent)   {}
func (NopObserver) RecordLifecycle(LifecycleEvent) {}
func (NopObserver) RecordRouting(RoutingEvent)     {}

// ObserverFuncs adapts optional callback functions into an Observer.
type ObserverFuncs struct {
	OnSession   func(SessionEvent)
	OnTransfer  func(TransferEvent)
	OnLifecycle func(LifecycleEvent)
	OnRouting   func(RoutingEvent)
}

func (f ObserverFuncs) RecordSession(e SessionEvent) {
	if f.OnSession != nil {
		f.OnSession(e)
	}
}

func (f ObserverFuncs) RecordTransfer(e TransferEvent) {
	if f.OnTransfer != nil {
		f.OnTransfer(e)
	}
}

func (f ObserverFuncs) RecordLifecycle(e LifecycleEvent) {
	if f.OnLifecycle != nil {
		f.OnLifecycle(e)
	}
}

func (f ObserverFuncs) RecordRouting(e RoutingEvent) {
	if f.OnRouting != nil {
		f.OnRouting(e)
	}
}

type observerContextKey struct{}

// ContextWithObserver attaches obs to ctx (or returns ctx unchanged if nil).
func ContextWithObserver(ctx context.Context, obs Observer) context.Context {
	if obs == nil {
		return ctx
	}
	return context.WithValue(ctx, observerContextKey{}, obs)
}

// ObserverFromContext returns the Observer stored in ctx, or NopObserver{}.
func ObserverFromContext(ctx context.Context) Observer {
	if ctx != nil {
		if obs, ok := ctx.Value(observerContextKey{}).(Observer); ok && obs != nil {
			return obs
		}
	}
	return NopObserver{}
}
