package py

import "runtime"

// Iterator steps through a Python iterator, as a for loop does: [Object.Iter] makes
// one. Next advances it; Item is the current item; Err is the exception that ended the
// iteration, if any; Close releases it.
//
//	it, err := o.Iter()
//	if err != nil {
//		return err
//	}
//	defer it.Close()
//	for it.Next() {
//		item := it.Item() // borrowed: valid until the next Next or Close
//		...
//	}
//	return it.Err()
//
// The current item is a reference the Iterator holds, and Item returns it borrowed, like
// a [Func]'s arguments: valid until the next call of Next or Close, after which the
// Iterator reuses the *Object for the next item (keep one with NewRef). Using it after
// Close panics; with [Config.CheckBorrows], so does using it after the next Next. Next
// releases the iterator as soon as the iteration ends; Close it anyway, for the loops
// that stop early.
//
// Like an [Object], an Iterator must be used inside Do or a Go function called from
// Python (not necessarily the same one), and by one goroutine at a time; one dropped
// without Close is released after the garbage collector finds it unreachable.
type Iterator struct {
	refs    *iterRefs
	cleanup runtime.Cleanup
	item    *Object // the current item: &slot, or with CheckBorrows a new Object per item
	slot    Object
	err     error
}

// iterRefs are the references an Iterator holds, which its GC cleanup releases.
type iterRefs struct {
	it, item uintptr
}

func releaseIterRefs(r *iterRefs) {
	if r.item != 0 {
		deferDecRef(r.item)
	}
	if r.it != 0 {
		deferDecRef(r.it)
	}
}

// Iter returns an Iterator over o: iter(o), so a TypeError if o is not iterable, and
// whatever o's __iter__ raises.
func (o *Object) Iter() (*Iterator, error) {
	o.live()
	p := call1(cObjectGetIter, o.p)
	if p == 0 {
		return nil, fetchError()
	}
	it := &Iterator{refs: &iterRefs{it: p}}
	it.cleanup = runtime.AddCleanup(it, releaseIterRefs, it.refs)
	return it, nil
}

// Next advances to the next item, releasing the current one, and reports whether there
// is one: false once the iterator is exhausted (StopIteration), has raised an exception
// (see Err), or is closed. The iterator is not called again after it has returned false.
func (it *Iterator) Next() bool {
	if it.refs.it == 0 {
		return false
	}
	it.drop()
	p := call1(cIterNext, it.refs.it) // a new reference, NULL at the end or on an exception
	if p == 0 {
		if call0(cErrOccurred) != 0 {
			it.err = fetchError()
		}
		decRef(it.refs.it)
		it.refs.it = 0
		it.cleanup.Stop()
		return false
	}
	it.refs.item = p
	if checkBorrows {
		it.item = &Object{p: p, borrowed: true}
	} else {
		it.slot = Object{p: p, borrowed: true}
		it.item = &it.slot
	}
	return true
}

// drop releases the current item, if any, and marks its *Object released.
func (it *Iterator) drop() {
	if it.refs.item == 0 {
		return
	}
	decRef(it.refs.item)
	it.refs.item = 0
	it.item.p, it.item.pre = 0, &releasedValue
	it.item = nil
}

// Item returns the current item, borrowed: valid until the next Next or Close. It is
// nil before the first Next and after Next has returned false.
func (it *Iterator) Item() *Object { return it.item }

// Err returns the exception the iterator raised, which ended the iteration, or nil if
// it ended because it was exhausted (or has not ended).
func (it *Iterator) Err() error { return it.err }

// Close releases the iterator and the current item. Closing a nil or closed Iterator
// does nothing; Err keeps its value.
func (it *Iterator) Close() {
	if it == nil {
		return
	}
	it.drop()
	if it.refs.it != 0 {
		decRef(it.refs.it)
		it.refs.it = 0
	}
	it.cleanup.Stop()
}

// Each yields each remaining item, borrowed as Item's is, until the iterator ends or
// yield returns false: range over it.Each (for item := range it.Each), then check Err.
// Breaking out of the loop leaves the Iterator where it is, still open.
func (it *Iterator) Each(yield func(*Object) bool) {
	for it.Next() {
		if !yield(it.item) {
			return
		}
	}
}

// ForEach calls fn with each item of iter(o), borrowed (valid only during that call; keep
// one with NewRef), and returns the first error fn returns, which stops the iteration,
// or the exception that getting an item raised. The iterator is released before ForEach
// returns, so a generator that fn stopped early runs its finally clauses then.
func (o *Object) ForEach(fn func(item *Object) error) error {
	it, err := o.Iter()
	if err != nil {
		return err
	}
	defer it.Close()
	for it.Next() {
		if err := fn(it.item); err != nil {
			return err
		}
	}
	return it.err
}
