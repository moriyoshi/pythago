package py

import (
	"runtime"
	"unsafe"
)

// HasAttr reports whether o has the attribute name, as Python's hasattr does: an
// AttributeError (from a missing attribute, a property or __getattr__) is false, and any
// other exception the lookup raises is returned.
func (o *Object) HasAttr(name string) (bool, error) {
	o.live()
	switch int32(callStr1(cObjectHasAttrStringWithError, o.p, name)) {
	case 1:
		return true, nil
	case 0:
		return false, nil
	}
	return false, fetchError()
}

// LookupAttr returns getattr(o, name) and true, or nil and false if o has no attribute
// name: an AttributeError raised by the lookup is cleared, as getattr(o, name, default)
// clears it, and any other exception is returned. Unlike [Object.Attr], a missing
// attribute costs no exception for Go to fetch.
func (o *Object) LookupAttr(name string) (*Object, bool, error) {
	o.live()
	s := cString(name)
	cell := getOutCell() // its p is the out-parameter: a local would escape
	cell.p = 0
	rc := int32(call3(cObjectGetOptionalAttrString, o.p, uintptr(unsafe.Pointer(s)), uintptr(unsafe.Pointer(&cell.p))))
	runtime.KeepAlive(s)
	p := cell.p
	putOutCell(cell)
	return optional(rc, p)
}

// LookupItem returns o[key] and true, or nil and false if the lookup raises KeyError,
// which it clears, as dict.get and Mapping.get do; any other exception (an IndexError
// from a sequence, a TypeError for an unhashable key) is returned. key is converted with
// [From].
func (o *Object) LookupItem(key any) (*Object, bool, error) {
	o.live()
	k, err := fromRaw(key)
	if err != nil {
		return nil, false, err
	}
	cell := getOutCell()
	cell.p = 0
	rc := int32(call3(cMappingGetOptionalItem, o.p, k, uintptr(unsafe.Pointer(&cell.p))))
	p := cell.p
	putOutCell(cell)
	r, ok, err := optional(rc, p) // the exception is fetched before k is released
	decRef(k)
	return r, ok, err
}

// optional wraps the result of a C API "optional" lookup: rc 1 with p a new reference,
// 0 for a missing one, -1 with an exception set.
func optional(rc int32, p uintptr) (*Object, bool, error) {
	switch rc {
	case 1:
		o, err := result(p)
		return o, err == nil, err
	case 0:
		return nil, false, nil
	}
	return nil, false, fetchError()
}

// DelAttr does del o.name.
func (o *Object) DelAttr(name string) error {
	o.live()
	return status(int32(callStr1(cObjectDelAttrString, o.p, name)))
}

// DelItem does del o[key]; key is converted with [From].
func (o *Object) DelItem(key any) error {
	o.live()
	k, err := fromRaw(key)
	if err != nil {
		return err
	}
	err = status(int32(call2(cObjectDelItem, o.p, k)))
	decRef(k)
	return err
}

// Contains reports whether v in o, as Python's in operator does (o's __contains__, else
// iteration); v is converted with [From].
func (o *Object) Contains(v any) (bool, error) {
	o.live()
	x, err := fromRaw(v)
	if err != nil {
		return false, err
	}
	rc := int32(call2(cSequenceContains, o.p, x))
	if rc < 0 {
		err = fetchError()
	}
	decRef(x)
	return rc == 1, err
}
