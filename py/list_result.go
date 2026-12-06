package py

// ListResult is a list a Func builds and returns on every call (aio's poll), without
// the garbage-collected *Object that From allocates for it: one Object, kept in the
// ListResult, holds each new list until the Func's return hands its reference to Python.
// That saves From's Object and GC cleanup per call, and building from a []any saves
// boxing the slice. The zero ListResult is ready to use. It must not be copied, nor used
// from two threads at once.
type ListResult struct{ o Object }

// Build converts items to a new list, each item as From converts it, and returns it. The
// *Object is r's and stays valid until the next Build: return it from the Func (which
// passes its reference to Python) or Close it. A list that was neither by then is
// released by that Build. It needs a thread state, as From does.
func (r *ListResult) Build(items []any) (*Object, error) {
	if r.o.p != 0 { // the last list was neither returned nor closed
		decRef(r.o.p)
	}
	r.o = Object{} // its cleanup stays zero: Close and the return's steal skip it
	p, err := build(buildList, len(items), func(i int) any { return items[i] })
	if err != nil {
		return nil, err
	}
	r.o.p = p
	return &r.o, nil
}
