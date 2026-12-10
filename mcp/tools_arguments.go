package mcp

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"hash/maphash"
	"reflect"
	"strconv"
	"unicode/utf8"
)

// GetArguments returns the Arguments as map[string]any for backward
// compatibility, nil when they are not an object. For a call to a tool that
// reads its arguments on demand, whose Arguments are nil, it returns the map
// decoded from RawArguments the first time a getter asks: the same map for
// every getter, and every copy of the request, within the call. A map set in
// Arguments, as by a hook, is returned instead. Bytes a before-call or
// before-any hook left in RawArguments, with the map as sent, give the map
// once those hooks ran, as BindArguments binds them; until then every later
// hook, an OnBeforeCallTool hook after an OnBeforeAny one too, reads the
// arguments sent. On demand, bytes a hook rewrote in RawArguments' own array
// before any getter ran are what a later hook's getters read.
func (r CallToolRequest) GetArguments() map[string]any {
	if args, ok := r.Params.Arguments.(map[string]any); ok {
		return args
	}
	if r.Params.Arguments == nil && r.Params.lazy != nil {
		args, _ := r.Params.lazy.get().(map[string]any)
		return args
	}
	return nil
}

// GetRawArguments returns the original arguments payload when available.
// For JSON-RPC requests this is json.RawMessage; otherwise it falls back to Arguments.
func (r CallToolRequest) GetRawArguments() any {
	if len(r.Params.RawArguments) > 0 {
		return r.Params.RawArguments
	}
	return r.Params.Arguments
}

// BindArguments unmarshals the arguments into target, a pointer, for working
// with strongly-typed arguments. A call no hook or middleware changed is
// bound from RawArguments, the bytes the client sent, numbers past 2^53
// exact. A typed handler binds the arguments a before-hook or middleware
// left, new map or changed in place, in the request a middleware was handed
// or in one it built; a replacement of RawArguments alone is read as the new
// bytes, and when both changed, the map is bound. Where the client sent no
// arguments and a before-call or before-any hook set both, the map is told
// against the hook's bytes instead: one that holds what they decode to, each
// number as the float64 nearest it, leaves the bytes bound as written, and
// only a map that differs from them is bound; where a middleware set both
// there, its bytes are bound and the map is not. Bytes rewritten where they
// lie, in RawArguments' own array, are bound as they stand, even when the
// map changed too; in a request a middleware decoded itself they go
// unnoticed and the map it decoded is bound, so replace RawArguments rather
// than write into it. A request a middleware built around the bytes sent,
// with no Arguments, reads as the call's own. Bytes a before-call or
// before-any hook leaves that are bound so, set where the client sent none
// too, are the call's arguments once those hooks ran: input validation
// judges them and the getters read them. Bytes that do not decode, not JSON
// or holding a number past a float64's range, leave no arguments: validation
// judges an empty object, as for none, the getters read none, and while
// those bytes reach the bind as the hook left them it fails even where they
// would bind, with the error of binding them or else of decoding them, its
// target left as it was. Bytes a middleware leaves, new, copied or rewritten
// in place, those included, are bound as they stand; the getters do not read
// them, and input validation judges them, as written, only where it runs
// inside the middleware chain (see server.WithInputValidationInsideMiddleware).
// Arguments that name a member twice are bound from their decode, which
// keeps the last of each whole and every number as written, as validation
// and the getters read them. Only the server's hooks, middlewares and input
// validation handler are followed: a tool's own handler that changes the
// arguments before it calls a typed one must hand it Arguments holding the
// changed map and RawArguments nil, or the new bytes. Names match as
// spelled, as input validation and the getters read them, not
// case-insensitively as encoding/json matches struct fields; a field tagged
// `case:ignore` folds again. Such a field binds every spelling of its name
// that differs only by case, each decoded into it in turn as encoding/json
// decodes a member named twice, so it can take values validation never
// judged, sent alone or beside the member it judged, unless the schema object
// holding it sets "additionalProperties": false, as the schema WithInputSchema
// generates does at every level. Otherwise encoding/json's rules apply.
func (r CallToolRequest) BindArguments(target any) error {
	if target == nil || reflect.ValueOf(target).Kind() != reflect.Pointer {
		return errors.New("target must be a non-nil pointer")
	}

	if len(r.Params.RawArguments) > 0 {
		changed, ok, note := r.Params.changedArgumentsNoting()
		if !ok {
			if r.Params.undecodableBytes() {
				return bindUndecodable(r.Params.RawArguments, target)
			}
			return bindJSONNoted(r.Params.RawArguments, target, r.Params.sentRepeatOf(r.Params.RawArguments, note))
		}
		if raw, isRaw := changed.(json.RawMessage); isRaw {
			return bindJSON(raw, target)
		}
		return bindValue(changed, target)
	}

	// Fast-path: already raw JSON
	if raw, ok := r.Params.Arguments.(json.RawMessage); ok {
		return bindJSON(raw, target)
	}
	return bindValue(r.Params.Arguments, target)
}

// bindJSON binds data, JSON text, into target. When an object in data names a
// member twice it binds data's decode instead (decodeLast), so that a repeated
// member whose value is an object is not merged into one field from both.
func bindJSON(data []byte, target any) error {
	return bindJSONNoted(data, target, repeatUnknown)
}

// bindJSONNoted binds data as bindJSON does, told by repeat what the decode
// that read data noted of a member named twice, and scanning data for one
// only when it noted nothing.
func bindJSONNoted(data []byte, target any, repeat repeatState) error {
	if repeat == repeatFound || repeat == repeatUnknown && repeatScan(data) {
		decoded, err := decodeLast(data)
		if err != nil {
			return err
		}
		return bindDecoded(decoded, target)
	}
	return unmarshalArguments(data, target)
}

// sentRepeatOf returns note, what changedArgumentsNoting found the decode that
// read sent noted of them as they stand, when data are sent's own array. For
// any other bytes it returns repeatUnknown, and they are scanned.
func (p CallToolParams) sentRepeatOf(data []byte, note repeatState) repeatState {
	if note == repeatUnknown || len(data) == 0 || len(data) != len(p.sent) || &data[0] != &p.sent[0] {
		return repeatUnknown
	}
	return note
}

// sentNote returns what the decode that read sent noted of a member named
// twice in them, when sum, the sum of sent as they stand, is the one that
// decode took; else repeatUnknown.
func (p CallToolParams) sentNote(sum uint64) repeatState {
	if p.sentRepeat == repeatUnknown || sum != p.repeatSum {
		return repeatUnknown
	}
	return p.sentRepeat
}

// undecodableBytes reports whether RawArguments are still the bytes a hook
// left that do not decode (undecodable), as the hooks left them.
func (p CallToolParams) undecodableBytes() bool {
	return p.undecodable && len(p.RawArguments) == len(p.sent) && &p.RawArguments[0] == &p.sent[0] &&
		maphash.Bytes(holdSeed, p.sent) == p.sentSum
}

// bindUndecodable returns the error of binding raw, bytes that do not decode,
// into target, and leaves target as it is: the error of binding them into a
// value of target's type when they do not bind, else the error of decoding
// them into an any. A nil pointer is bound into itself, which writes nothing
// and gives its own error.
func bindUndecodable(raw []byte, target any) error {
	if reflect.ValueOf(target).IsNil() {
		return bindJSON(raw, target)
	}
	if err := bindJSON(raw, reflect.New(reflect.TypeOf(target).Elem()).Interface()); err != nil {
		return err
	}
	var arguments any
	if err := json.Unmarshal(raw, &arguments); err != nil {
		return err
	}
	// A guard: bytes that decode reach here only through a collision of
	// undecodableBytes' sum, and must not bind as if they had.
	return errors.New("arguments do not decode")
}

// bindValue binds v, arguments as the getters read them, into target. JSON
// text v holds, a json.RawMessage a hook or middleware put in a map, may name
// a member twice: v's encoding is then bound as bindJSON binds it. A value
// built of what the getters' decode holds encodes no name twice and is bound
// without the scan.
func bindValue(v, target any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("failed to marshal arguments: %w", err)
	}
	if !mayHoldText(v) {
		return unmarshalArguments(data, target)
	}
	return bindJSON(data, target)
}

// mayHoldText reports whether v may hold a value that encodes itself, such
// as a json.RawMessage, whose text can name a member twice: false only when
// v is built of maps, lists, strings, numbers, booleans and nulls as the
// getters' decode builds them, and every name is valid UTF-8, which the
// encoding keeps (two invalid names can encode alike).
func mayHoldText(v any) bool {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			if !utf8.ValidString(k) {
				return true
			}
			switch e.(type) {
			case string, float64, bool, nil, json.Number:
			default:
				if mayHoldText(e) {
					return true
				}
			}
		}
		return false
	case []any:
		for _, e := range v {
			switch e.(type) {
			case string, float64, bool, nil, json.Number:
			default:
				if mayHoldText(e) {
					return true
				}
			}
		}
		return false
	case string, float64, bool, nil, json.Number:
		return false
	}
	return true
}

// bindDecoded binds decoded, decodeLast's value, which names no member twice,
// into target.
func bindDecoded(decoded, target any) error {
	data, err := json.Marshal(decoded)
	if err != nil {
		return fmt.Errorf("failed to marshal arguments: %w", err)
	}
	return unmarshalArguments(data, target)
}

// bindOptions are encoding/json's rules, except that a member binds a field
// only under the field's name as spelled. Joined once: a join per call costs
// an allocation.
var bindOptions = jsonv2.JoinOptions(json.DefaultOptionsV1(), jsonv2.MatchCaseInsensitiveNames(false))

// unmarshalArguments decodes data into target as BindArguments binds.
func unmarshalArguments(data []byte, target any) error {
	return jsonv2.Unmarshal(data, target, bindOptions)
}

// changedArguments returns the arguments the getters read and true when a
// hook or middleware may have seen the call and they no longer hold what its
// decode read from the bytes the client sent (sent): a new value, nil for a
// tool that reads its arguments at once, or the map changed in place. The
// getters' map of a tool that reads its arguments on demand counts only once
// a getter built it, and nil there means as sent. A request built in process
// carries no sent bytes, and its RawArguments are bound as they are; so are
// bytes a hook or middleware rewrote in their own array, which the sum taken
// before any of them ran tells (one more pass over sent, no allocation, and
// only for a call they may have seen that has a map to compare).
func (p CallToolParams) changedArguments() (any, bool) {
	changed, ok, _ := p.changedArgumentsNoting()
	return changed, ok
}

// changedArgumentsNoting answers as changedArguments does and, when it finds
// no change, what the decode that read sent noted of a member named twice in
// them, while their sum is still the one that decode took (sentNote). Else
// the note is repeatUnknown.
func (p CallToolParams) changedArgumentsNoting() (any, bool, repeatState) {
	if !p.exposed || len(p.sent) == 0 {
		if p.sentRepeat == repeatUnknown {
			return nil, false, repeatUnknown
		}
		return nil, false, p.sentNote(maphash.Bytes(holdSeed, p.sent))
	}
	if p.undecodable {
		// sent leave no arguments: a map is one set since.
		if p.Arguments != nil {
			return p.Arguments, true, repeatUnknown
		}
		return nil, false, repeatUnknown
	}
	current := p.Arguments
	if current == nil && p.lazy != nil {
		if !p.lazy.built.Load() {
			return nil, false, repeatUnknown
		}
		current = p.lazy.get()
	}
	// sent shares RawArguments' array: bytes rewritten where they lie are
	// no longer what the map was decoded from, and are bound as new bytes.
	sum := maphash.Bytes(holdSeed, p.sent)
	if sum != p.sentSum {
		return nil, false, repeatUnknown
	}
	note := p.sentNote(sum)
	walk := holdWalk{data: p.sent}
	if walk.holds(current) {
		return nil, false, note
	}
	// A false that is no difference found is settled by the decode: taken
	// for a change, it would bind the map's float64s where validation judged
	// the numbers as written.
	if (walk.doubt || note == repeatFound || note == repeatUnknown && repeatScan(p.sent)) && decodesTo(p.sent, current) {
		return nil, false, note
	}
	return current, true, repeatUnknown
}

// decodesTo reports whether sent decodes to v, by decoding it.
func decodesTo(sent []byte, v any) bool {
	var decoded any
	return json.Unmarshal(sent, &decoded) == nil && reflect.DeepEqual(decoded, v)
}

// GetString returns a string argument by key, or the default value if not found
func (r CallToolRequest) GetString(key string, defaultValue string) string {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		if str, ok := val.(string); ok {
			return str
		}
	}
	return defaultValue
}

// RequireString returns a string argument by key, or an error if not found or not a string
func (r CallToolRequest) RequireString(key string) (string, error) {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		if str, ok := val.(string); ok {
			return str, nil
		}
		return "", fmt.Errorf("argument %q is not a string", key)
	}
	return "", fmt.Errorf("required argument %q not found", key)
}

// GetInt returns an int argument by key, or the default value if not found.
// It truncates a fraction and does not range-check a float64; RequireWholeInt
// refuses both.
func (r CallToolRequest) GetInt(key string, defaultValue int) int {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case int:
			return v
		case float64:
			return int(v)
		case string:
			if i, err := strconv.Atoi(v); err == nil {
				return i
			}
		}
	}
	return defaultValue
}

// RequireInt returns an int argument by key, or an error if not found or not convertible to int.
// It truncates a fraction and does not range-check a float64; RequireWholeInt
// refuses both, with a typed reason.
func (r CallToolRequest) RequireInt(key string) (int, error) {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case int:
			return v, nil
		case float64:
			return int(v), nil
		case string:
			if i, err := strconv.Atoi(v); err == nil {
				return i, nil
			}
			return 0, fmt.Errorf("argument %q cannot be converted to int", key)
		default:
			return 0, fmt.Errorf("argument %q is not an int", key)
		}
	}
	return 0, fmt.Errorf("required argument %q not found", key)
}

// GetFloat returns a float64 argument by key, or the default value if not found
func (r CallToolRequest) GetFloat(key string, defaultValue float64) float64 {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case float64:
			return v
		case int:
			return float64(v)
		case string:
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				return f
			}
		}
	}
	return defaultValue
}

// RequireFloat returns a float64 argument by key, or an error if not found or not convertible to float64
func (r CallToolRequest) RequireFloat(key string) (float64, error) {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case float64:
			return v, nil
		case int:
			return float64(v), nil
		case string:
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				return f, nil
			}
			return 0, fmt.Errorf("argument %q cannot be converted to float64", key)
		default:
			return 0, fmt.Errorf("argument %q is not a float64", key)
		}
	}
	return 0, fmt.Errorf("required argument %q not found", key)
}

// GetBool returns a bool argument by key, or the default value if not found
func (r CallToolRequest) GetBool(key string, defaultValue bool) bool {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case bool:
			return v
		case string:
			if b, err := strconv.ParseBool(v); err == nil {
				return b
			}
		case int:
			return v != 0
		case float64:
			return v != 0
		}
	}
	return defaultValue
}

// RequireBool returns a bool argument by key, or an error if not found or not convertible to bool
func (r CallToolRequest) RequireBool(key string) (bool, error) {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case bool:
			return v, nil
		case string:
			if b, err := strconv.ParseBool(v); err == nil {
				return b, nil
			}
			return false, fmt.Errorf("argument %q cannot be converted to bool", key)
		case int:
			return v != 0, nil
		case float64:
			return v != 0, nil
		default:
			return false, fmt.Errorf("argument %q is not a bool", key)
		}
	}
	return false, fmt.Errorf("required argument %q not found", key)
}

// GetStringSlice returns a string slice argument by key, or the default value if not found
func (r CallToolRequest) GetStringSlice(key string, defaultValue []string) []string {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case []string:
			return v
		case []any:
			result := make([]string, 0, len(v))
			for _, item := range v {
				if str, ok := item.(string); ok {
					result = append(result, str)
				}
			}
			return result
		}
	}
	return defaultValue
}

// RequireStringSlice returns a string slice argument by key, or an error if not found or not convertible to string slice
func (r CallToolRequest) RequireStringSlice(key string) ([]string, error) {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case []string:
			return v, nil
		case []any:
			result := make([]string, 0, len(v))
			for i, item := range v {
				if str, ok := item.(string); ok {
					result = append(result, str)
				} else {
					return nil, fmt.Errorf("item %d in argument %q is not a string", i, key)
				}
			}
			return result, nil
		default:
			return nil, fmt.Errorf("argument %q is not a string slice", key)
		}
	}
	return nil, fmt.Errorf("required argument %q not found", key)
}

// GetIntSlice returns an int slice argument by key, or the default value if not found.
// It truncates a fraction and does not range-check a float64; RequireWholeIntSlice
// refuses both.
func (r CallToolRequest) GetIntSlice(key string, defaultValue []int) []int {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case []int:
			return v
		case []any:
			result := make([]int, 0, len(v))
			for _, item := range v {
				switch num := item.(type) {
				case int:
					result = append(result, num)
				case float64:
					result = append(result, int(num))
				case string:
					if i, err := strconv.Atoi(num); err == nil {
						result = append(result, i)
					}
				}
			}
			return result
		}
	}
	return defaultValue
}

// RequireIntSlice returns an int slice argument by key, or an error if not found or not convertible to int slice.
// It truncates a fraction and does not range-check a float64; RequireWholeIntSlice
// refuses both.
func (r CallToolRequest) RequireIntSlice(key string) ([]int, error) {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case []int:
			return v, nil
		case []any:
			result := make([]int, 0, len(v))
			for i, item := range v {
				switch num := item.(type) {
				case int:
					result = append(result, num)
				case float64:
					result = append(result, int(num))
				case string:
					if n, err := strconv.Atoi(num); err == nil {
						result = append(result, n)
					} else {
						return nil, fmt.Errorf("item %d in argument %q cannot be converted to int", i, key)
					}
				default:
					return nil, fmt.Errorf("item %d in argument %q is not an int", i, key)
				}
			}
			return result, nil
		default:
			return nil, fmt.Errorf("argument %q is not an int slice", key)
		}
	}
	return nil, fmt.Errorf("required argument %q not found", key)
}

// GetFloatSlice returns a float64 slice argument by key, or the default value if not found
func (r CallToolRequest) GetFloatSlice(key string, defaultValue []float64) []float64 {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case []float64:
			return v
		case []any:
			result := make([]float64, 0, len(v))
			for _, item := range v {
				switch num := item.(type) {
				case float64:
					result = append(result, num)
				case int:
					result = append(result, float64(num))
				case string:
					if f, err := strconv.ParseFloat(num, 64); err == nil {
						result = append(result, f)
					}
				}
			}
			return result
		}
	}
	return defaultValue
}

// RequireFloatSlice returns a float64 slice argument by key, or an error if not found or not convertible to float64 slice
func (r CallToolRequest) RequireFloatSlice(key string) ([]float64, error) {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case []float64:
			return v, nil
		case []any:
			result := make([]float64, 0, len(v))
			for i, item := range v {
				switch num := item.(type) {
				case float64:
					result = append(result, num)
				case int:
					result = append(result, float64(num))
				case string:
					if f, err := strconv.ParseFloat(num, 64); err == nil {
						result = append(result, f)
					} else {
						return nil, fmt.Errorf("item %d in argument %q cannot be converted to float64", i, key)
					}
				default:
					return nil, fmt.Errorf("item %d in argument %q is not a float64", i, key)
				}
			}
			return result, nil
		default:
			return nil, fmt.Errorf("argument %q is not a float64 slice", key)
		}
	}
	return nil, fmt.Errorf("required argument %q not found", key)
}

// GetBoolSlice returns a bool slice argument by key, or the default value if not found
func (r CallToolRequest) GetBoolSlice(key string, defaultValue []bool) []bool {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case []bool:
			return v
		case []any:
			result := make([]bool, 0, len(v))
			for _, item := range v {
				switch b := item.(type) {
				case bool:
					result = append(result, b)
				case string:
					if parsed, err := strconv.ParseBool(b); err == nil {
						result = append(result, parsed)
					}
				case int:
					result = append(result, b != 0)
				case float64:
					result = append(result, b != 0)
				}
			}
			return result
		}
	}
	return defaultValue
}

// RequireBoolSlice returns a bool slice argument by key, or an error if not found or not convertible to bool slice
func (r CallToolRequest) RequireBoolSlice(key string) ([]bool, error) {
	args := r.GetArguments()
	if val, ok := args[key]; ok {
		switch v := val.(type) {
		case []bool:
			return v, nil
		case []any:
			result := make([]bool, 0, len(v))
			for i, item := range v {
				switch b := item.(type) {
				case bool:
					result = append(result, b)
				case string:
					if parsed, err := strconv.ParseBool(b); err == nil {
						result = append(result, parsed)
					} else {
						return nil, fmt.Errorf("item %d in argument %q cannot be converted to bool", i, key)
					}
				case int:
					result = append(result, b != 0)
				case float64:
					result = append(result, b != 0)
				default:
					return nil, fmt.Errorf("item %d in argument %q is not a bool", i, key)
				}
			}
			return result, nil
		default:
			return nil, fmt.Errorf("argument %q is not a bool slice", key)
		}
	}
	return nil, fmt.Errorf("required argument %q not found", key)
}

func ParseArgument(request CallToolRequest, key string, defaultVal any) any {
	args := request.GetArguments()
	if _, ok := args[key]; !ok {
		return defaultVal
	} else {
		return args[key]
	}
}

// ParseBoolean extracts and converts a boolean parameter from a CallToolRequest.
// If the key is not found in the Arguments map, the defaultValue is returned.
// Strings are read as strconv.ParseBool does ("true", "1", "f", ...).
func ParseBoolean(request CallToolRequest, key string, defaultValue bool) bool {
	v := ParseArgument(request, key, defaultValue)
	return toBool(v)
}

// ParseInt64 extracts and converts an int64 parameter from a CallToolRequest.
// It accepts the built-in integer types, floats (truncated toward zero), bools
// (as 0 or 1), and strings or json.Number holding a base-10 integer with an
// optional sign and surrounding space; base prefixes, decimal points and
// exponents are invalid. A missing key, nil, an unsupported type (pointers and
// named types included), invalid text, NaN, an infinity or a value outside
// int64's range returns defaultValue.
func ParseInt64(request CallToolRequest, key string, defaultValue int64) int64 {
	n, ok := checkedSigned(ParseArgument(request, key, defaultValue), 64)
	if !ok {
		return defaultValue
	}
	return n
}

// ParseInt32 extracts and converts an int32 parameter from a CallToolRequest.
// It accepts what ParseInt64 accepts and returns defaultValue for a value
// outside int32's range.
func ParseInt32(request CallToolRequest, key string, defaultValue int32) int32 {
	n, ok := checkedSigned(ParseArgument(request, key, defaultValue), 32)
	if !ok {
		return defaultValue
	}
	return int32(n)
}

// ParseInt16 extracts and converts an int16 parameter from a CallToolRequest.
// It accepts what ParseInt64 accepts and returns defaultValue for a value
// outside int16's range.
func ParseInt16(request CallToolRequest, key string, defaultValue int16) int16 {
	n, ok := checkedSigned(ParseArgument(request, key, defaultValue), 16)
	if !ok {
		return defaultValue
	}
	return int16(n)
}

// ParseInt8 extracts and converts an int8 parameter from a CallToolRequest.
// It accepts what ParseInt64 accepts and returns defaultValue for a value
// outside int8's range.
func ParseInt8(request CallToolRequest, key string, defaultValue int8) int8 {
	n, ok := checkedSigned(ParseArgument(request, key, defaultValue), 8)
	if !ok {
		return defaultValue
	}
	return int8(n)
}

// ParseInt extracts and converts an int parameter from a CallToolRequest.
// It accepts what ParseInt64 accepts and returns defaultValue for a value
// outside int's range on the target platform.
func ParseInt(request CallToolRequest, key string, defaultValue int) int {
	n, ok := checkedSigned(ParseArgument(request, key, defaultValue), strconv.IntSize)
	if !ok {
		return defaultValue
	}
	return int(n)
}

// ParseUInt extracts and converts a uint parameter from a CallToolRequest.
// It accepts what ParseUInt64 accepts and returns defaultValue for a value
// outside uint's range on the target platform.
func ParseUInt(request CallToolRequest, key string, defaultValue uint) uint {
	n, ok := checkedUnsigned(ParseArgument(request, key, defaultValue), strconv.IntSize)
	if !ok {
		return defaultValue
	}
	return uint(n)
}

// ParseUInt64 extracts and converts a uint64 parameter from a CallToolRequest.
// It accepts the built-in integer types, floats (truncated toward zero), bools
// (as 0 or 1), and strings or json.Number holding an unsigned base-10 integer
// with surrounding space; a sign, base prefixes, decimal points and exponents
// are invalid. A missing key, nil, an unsupported type (pointers and named
// types included), invalid text, any negative number (fractions above -1
// included), NaN, an infinity or a value outside uint64's range returns
// defaultValue.
func ParseUInt64(request CallToolRequest, key string, defaultValue uint64) uint64 {
	n, ok := checkedUnsigned(ParseArgument(request, key, defaultValue), 64)
	if !ok {
		return defaultValue
	}
	return n
}

// ParseUInt32 extracts and converts a uint32 parameter from a CallToolRequest.
// It accepts what ParseUInt64 accepts and returns defaultValue for a value
// outside uint32's range.
func ParseUInt32(request CallToolRequest, key string, defaultValue uint32) uint32 {
	n, ok := checkedUnsigned(ParseArgument(request, key, defaultValue), 32)
	if !ok {
		return defaultValue
	}
	return uint32(n)
}

// ParseUInt16 extracts and converts a uint16 parameter from a CallToolRequest.
// It accepts what ParseUInt64 accepts and returns defaultValue for a value
// outside uint16's range.
func ParseUInt16(request CallToolRequest, key string, defaultValue uint16) uint16 {
	n, ok := checkedUnsigned(ParseArgument(request, key, defaultValue), 16)
	if !ok {
		return defaultValue
	}
	return uint16(n)
}

// ParseUInt8 extracts and converts a uint8 parameter from a CallToolRequest.
// It accepts what ParseUInt64 accepts and returns defaultValue for a value
// outside uint8's range.
func ParseUInt8(request CallToolRequest, key string, defaultValue uint8) uint8 {
	n, ok := checkedUnsigned(ParseArgument(request, key, defaultValue), 8)
	if !ok {
		return defaultValue
	}
	return uint8(n)
}

// ParseFloat32 extracts and converts a float32 parameter from a CallToolRequest.
func ParseFloat32(request CallToolRequest, key string, defaultValue float32) float32 {
	v := ParseArgument(request, key, defaultValue)
	return toFloat32(v)
}

// ParseFloat64 extracts and converts a float64 parameter from a CallToolRequest.
func ParseFloat64(request CallToolRequest, key string, defaultValue float64) float64 {
	v := ParseArgument(request, key, defaultValue)
	return toFloat64(v)
}

// ParseString extracts and converts a string parameter from a CallToolRequest.
func ParseString(request CallToolRequest, key string, defaultValue string) string {
	v := ParseArgument(request, key, defaultValue)
	return toString(v)
}

// ParseStringMap extracts and converts a string map parameter from a CallToolRequest.
func ParseStringMap(request CallToolRequest, key string, defaultValue map[string]any) map[string]any {
	v := ParseArgument(request, key, defaultValue)
	return toStringMap(v)
}
