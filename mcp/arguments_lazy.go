package mcp

import (
	"encoding/json"
	"hash/maphash"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/pbednarcik/flexmcp/internal/argsdecode"
)

func init() {
	argsdecode.SetOnDemand = func(params any, onDemand func(name string) bool) {
		params.(*CallToolParams).onDemand = onDemand
	}
	argsdecode.AtOnce = func(params any) {
		p := params.(*CallToolParams)
		if p.Arguments == nil && p.lazy != nil {
			p.lazy.atOnce.Store(true)
			p.Arguments = p.lazy.get()
			p.lazy = nil
		}
	}
	argsdecode.Decoded = func(params any) any {
		p := params.(*CallToolParams)
		if p.Arguments == nil && p.lazy != nil {
			return p.lazy.get()
		}
		return p.Arguments
	}
	argsdecode.MarkRoundTrip = func(params any) {
		params.(*CallToolParams).roundTrip = true
	}
	argsdecode.MarkExposed = func(params any) {
		p := params.(*CallToolParams)
		p.exposed = true
		// Marked as decoded: the decode's sum, when it took one, is of the
		// same bytes.
		if p.sentRepeat != repeatUnknown {
			p.sentSum = p.repeatSum
		} else {
			p.sentSum = maphash.Bytes(holdSeed, p.sent)
		}
	}
	argsdecode.CallOf = func(p CallToolParams) argsdecode.Call {
		return argsdecode.Call{Sent: p.sent, Raw: p.RawArguments, Arguments: p.Arguments, Getters: p.lazy, RoundTrip: p.roundTrip, SentSum: p.sentSum, Exposed: p.exposed, Undecodable: p.undecodable, SentRepeat: uint8(p.sentRepeat), RepeatSum: p.repeatSum}
	}
	argsdecode.Rejoin = func(handed CallToolParams, call argsdecode.Call) CallToolParams {
		return handed.rejoined(call)
	}
	argsdecode.BindsSent = func(p CallToolParams) bool { return p.bindsSent() }
	argsdecode.BindsBytes = func(p CallToolParams) bool {
		if len(p.RawArguments) == 0 || p.undecodableBytes() {
			return false
		}
		_, changed := p.changedArguments()
		return !changed
	}
	argsdecode.FollowBytes = func(params any, onDemand func(name string) bool) {
		p := params.(*CallToolParams)
		*p = p.followBytes(onDemand)
	}
	argsdecode.Settle = func(params any) {
		p := params.(*CallToolParams)
		if p.Arguments == nil && p.lazy != nil && p.lazy.atOnce.Load() {
			p.Arguments = p.lazy.get()
			p.lazy = nil
		}
	}
}

// rejoined returns p, the params of the request a middleware handed down,
// with the marks of call, the call they belong to. Params that still carry
// its mark are the call's own, or a copy, and stay as they are, a nil a
// middleware set in Arguments too. Params built field by field lost it:
// BindArguments would bind their bytes whatever became of the map. They are
// marked, and unless a decode of their own gave them bytes to compare
// against, given the bytes the call's decode read with their sum, not the
// RawArguments a hook may have set since, which are bound when the map still
// holds what was sent, and the call's round-trip mark. The mark is given
// whatever map they carry, one the middleware built itself too, whose
// numbers validation never judged: RequireWholeInt is then stricter than it
// need be, never laxer. A call no one marked, its middleware added once it
// was decoded, has its bytes summed here; so have params a decode of their
// own gave bytes, as they stand, so that bytes a middleware wrote into its
// own decode before it handed the request down go unnoticed. Built around
// the call's RawArguments without Arguments, they mean the arguments as
// they stand, and are first given the call's, so that the getters read them
// and a change made in place is bound. Params with no Arguments and other
// bytes, or none, are bound as they are.
func (p CallToolParams) rejoined(call argsdecode.Call) CallToolParams {
	if p.exposed {
		return p
	}
	if p.Arguments == nil && p.lazy == nil {
		if len(call.Raw) == 0 || len(p.RawArguments) != len(call.Raw) || &p.RawArguments[0] != &call.Raw[0] {
			return p
		}
		p.Arguments = call.Arguments
		p.lazy, _ = call.Getters.(*lazyArguments)
	}
	p.exposed = true
	if len(p.sent) == 0 {
		p.sent = call.Sent
		p.sentRepeat = repeatState(call.SentRepeat)
		p.repeatSum = call.RepeatSum
		p.sentSum = call.SentSum
		p.undecodable = call.Undecodable
		if !call.Exposed {
			p.sentSum = maphash.Bytes(holdSeed, p.sent)
		}
		p.roundTrip = call.RoundTrip
	} else {
		p.sentSum = maphash.Bytes(holdSeed, p.sent)
	}
	return p
}

// followBytes returns p, a call's params once the hooks before it ran, with
// the arguments of the RawArguments BindArguments would bind when those are
// not the bytes the map was decoded from: new bytes beside a map still as
// sent, bytes rewritten where they lie, whatever became of the map, or bytes
// set where none were sent, or in a request a hook built, with no map. Input
// validation, the getters, the hooks after the call, the middlewares and the
// bind then all read the hook's bytes, which become the call's sent bytes, so
// that a middleware's later change is told against them. New bytes beside a
// changed map are left as they are: the map is bound, as BindArguments has it.
// Bytes that do not decode, not JSON or holding a number past a float64's
// range, leave no arguments and are marked undecodable, so that nothing of
// them is read and BindArguments fails on them, even where they would bind.
// A call to a tool that reads its arguments on demand, as onDemand tells by
// the tool's name for a call that sent none, leaves the hook's bytes to the
// getters, and Arguments nil. When a hook cleared RawArguments of such a
// call, the getters' map becomes Arguments, so that validation, the getters
// and the bind read one map, as for a call decoded at once; when the hook
// wrote into the bytes sent before any getter built the map, the map would
// read what it wrote, which no one judged, so the call keeps no arguments. A
// hook that left the bytes pays one pass over them.
func (p CallToolParams) followBytes(onDemand func(name string) bool) CallToolParams {
	if len(p.RawArguments) == 0 {
		if p.exposed && p.Arguments == nil && p.lazy != nil {
			if p.lazy.built.Load() || maphash.Bytes(holdSeed, p.sent) == p.sentSum {
				p.Arguments = p.lazy.get()
			}
			p.lazy = nil
		}
		return p
	}
	if !p.exposed || len(p.sent) == 0 {
		// No bytes to tell a change against: the client sent none, or a hook
		// built the request. A map set beside the bytes is bound, as
		// BindArguments binds a changed map.
		raw := p.RawArguments
		if p.Arguments == nil && p.lazy == nil {
			if onDemand != nil && onDemand(p.Name) && json.Valid(raw) && argumentNumbersInRange(raw) {
				p.lazy = &lazyArguments{raw: raw}
			} else if arguments, ok := decodeFollowed(raw); ok {
				p.Arguments = arguments
			} else {
				p.undecodable = true
			}
		}
		p.exposed = true
		p.sent = raw
		p.sentSum = maphash.Bytes(holdSeed, raw)
		p.roundTrip = false
		return p
	}
	inPlace := maphash.Bytes(holdSeed, p.sent) != p.sentSum
	replaced := len(p.RawArguments) != len(p.sent) || &p.RawArguments[0] != &p.sent[0]
	if !inPlace && !replaced {
		return p
	}
	if !inPlace {
		if _, changed := p.changedArguments(); changed {
			return p
		}
	}
	raw := p.RawArguments
	lazy := p.lazy != nil
	p.sent = raw
	p.sentSum = maphash.Bytes(holdSeed, raw)
	p.roundTrip = false
	p.Arguments = nil
	p.lazy = nil
	if lazy && json.Valid(raw) && argumentNumbersInRange(raw) {
		p.lazy = &lazyArguments{raw: raw}
		return p
	}
	var ok bool
	p.Arguments, ok = decodeFollowed(raw)
	p.undecodable = !ok
	return p
}

// bindsSent reports whether BindArguments binds p's RawArguments as the
// bytes the map was decoded from (argsdecode.BindsSent): p is marked, its
// RawArguments are sent, which decode and were not written since their sum
// was taken, and the map, built or left to the getters, still holds them
// (changedArguments). One pass over sent for the sum, and changedArguments'.
func (p CallToolParams) bindsSent() bool {
	if !p.exposed || p.undecodable || len(p.sent) == 0 || len(p.RawArguments) != len(p.sent) ||
		&p.RawArguments[0] != &p.sent[0] || maphash.Bytes(holdSeed, p.sent) != p.sentSum {
		return false
	}
	_, changed := p.changedArguments()
	return !changed
}

// decodeFollowed returns the value json.Unmarshal into an any builds of raw,
// bytes a hook left, and whether it could; json.Unmarshal can leave part of
// a value behind its error, which is dropped.
func decodeFollowed(raw []byte) (any, bool) {
	if arguments, ok := decodeArgumentsFast(raw); ok {
		return arguments, true
	}
	var arguments any
	if json.Unmarshal(raw, &arguments) != nil {
		return nil, false
	}
	return arguments, true
}

// lazyArguments holds the arguments of a call whose tool reads them on
// demand, and builds from them, the first time a getter asks, the value
// json.Unmarshal into an any builds: once per call, shared by every copy of
// the request, which all hold the same pointer.
type lazyArguments struct {
	once  sync.Once
	raw   json.RawMessage
	value any
	// atOnce records that a copy of the request was given its Arguments at
	// once (argsdecode.AtOnce), for argsdecode.Settle to give every other.
	atOnce atomic.Bool
	// built is set once value holds the decode, so that a reader that only
	// compares the map never builds one no getter asked for.
	built atomic.Bool
}

// get returns the arguments decoded, decoding them on the first call.
func (l *lazyArguments) get() any {
	l.once.Do(func() {
		if value, ok := decodeArgumentsFast(l.raw); ok {
			l.value = value
			return
		}
		// The decode cannot fail but on bytes a hook left (followBytes): the
		// client's are valid JSON, since the request's decode copied them, and
		// every number is in range (argumentNumbersInRange). A syntax error
		// leaves no part of a value behind it, so a hook's bytes that are not
		// JSON leave nil, as at once.
		_ = json.Unmarshal(l.raw, &l.value)
	})
	l.built.Store(true)
	return l.value
}

// argumentNumbersInRange reports whether every number in raw, a valid JSON
// text, is in a float64's range: the one check json.Unmarshal into an any
// makes that copying raw does not, so arguments it accepts decode on demand
// exactly as at once, and a call it refuses is decoded at once, to fail with
// json.Unmarshal's error. Only a literal with an exponent, or of more than 308
// digits, can be out of range, so only those are parsed; the scan allocates
// for nothing else.
func argumentNumbersInRange(raw []byte) bool {
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c == '"':
			for i++; i < len(raw) && raw[i] != '"'; i++ {
				if raw[i] == '\\' {
					i++
				}
			}
		case c == '-' || '0' <= c && c <= '9':
			start, digits, exponent := i, 0, false
			for ; i < len(raw); i++ {
				d := raw[i]
				if '0' <= d && d <= '9' {
					digits++
				} else if d == 'e' || d == 'E' {
					exponent = true
				} else if d != '-' && d != '+' && d != '.' {
					break
				}
			}
			if exponent || digits > 308 {
				if _, err := strconv.ParseFloat(string(raw[start:i]), 64); err != nil {
					return false
				}
			}
			i--
		}
	}
	return true
}
