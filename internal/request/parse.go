package request

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/linyows/jmapc"
	"github.com/linyows/jmapc/internal/spec"
)

// Extension is the suffix that marks a file as a JMAP request.
const Extension = ".jmap.json"

// The members a request file carries for the generator rather than for the
// server all begin with an underscore, which is the whole rule: an underscore
// means jmapc reads it, and anything else is the JMAP Request object as RFC
// 8620 defines it. JMAP names its own members in lowerCamelCase, so nothing it
// adds later can collide.
//
// An underscore rather than a dot, because jmapc writes the path to a problem
// with dots — methodCalls[0].arguments.filter — and a member named ".comment"
// would read as part of one.
const (
	// DocMember documents the request and becomes the generated function's
	// comment.
	DocMember = "_doc"
	// ReturnsMember names the call whose response the function returns.
	ReturnsMember = "_returns"
	// WatchesMember names the call whose state drives a watch: the generated
	// client follows that type's changes, calling the request whenever the
	// server says there is something to catch up on.
	WatchesMember = "_watches"
	// PagesMember names the call a generated pager advances: one request
	// answers with one window of a longer list, and the pager asks for the
	// next until there is none.
	PagesMember = "_pages"
	// CreatedIDsMember asks for the creation ids of a request to be carried in
	// and out, so that one request can go on from where another left off.
	CreatedIDsMember = "_createdIds"
	// SchemaMember names the JSON Schema an editor checks the file against,
	// which "jmapc schema" writes. jmapc reads it only to allow it.
	SchemaMember = "$schema"
	// CommentArgument explains what a call is for. It sits in that call's
	// arguments, and the generator strips it before the request goes out:
	// RFC 8620 requires a server to reject an argument it does not know.
	CommentArgument = "_comment"
)

// Parser reads request files and checks them against a catalogue.
type Parser struct {
	// Spec is the catalogue the requests are checked against.
	Spec *spec.Spec
	// Properties are the named sets of properties a request may ask for by
	// name, and is nil where the project declares none.
	Properties *PropertySets
}

// NewParser returns a parser that checks requests against s.
func NewParser(s *spec.Spec) *Parser {
	return &Parser{Spec: s}
}

// fileSyntax is the shape of a request file: a JMAP Request object, plus the few
// members the generator needs and the server ignores.
// A member jmapc reads begins with an underscore and one the specification
// defines does not, so that a reader can tell at a glance which is which.
type fileSyntax struct {
	// Schema names the JSON Schema an editor checks the file against. It is
	// the one member here that is neither jmapc's nor the specification's:
	// "$schema" is what an editor looks for, and jmapc reads the file whether
	// it is there or not.
	Schema string `json:"$schema"`
	// Doc documents the request, and becomes the generated function's comment.
	Doc string `json:"_doc"`
	// Returns names the call whose result the generated function returns. It
	// may be left out, in which case every result is returned.
	Returns string `json:"_returns"`
	// CreatedIDs asks the generated function to take the creation ids of an
	// earlier request and to report its own.
	CreatedIDs bool `json:"_createdIds"`
	// Watches names the call whose state a watching client follows, and asks
	// for the function that follows it.
	Watches string `json:"_watches"`
	// Pages names the call a pager advances, and asks for the function that
	// walks the whole of what one request returns a window of.
	Pages string `json:"_pages"`
	// Using lists the capabilities the request declares, as RFC 8620 defines
	// it. It may be left out, in which case it is derived from the methods
	// called.
	Using []string `json:"using"`
	// MethodCalls are the calls the request makes, as RFC 8620 defines them.
	MethodCalls []json.RawMessage `json:"methodCalls"`
}

// capabilityAliases lets a request name a capability by a short name instead of
// its full URI.
var capabilityAliases = map[string]string{
	"core":             spec.CapabilityCore,
	"mail":             spec.CapabilityMail,
	"submission":       "urn:ietf:params:jmap:submission",
	"vacationresponse": "urn:ietf:params:jmap:vacationresponse",
	"contacts":         spec.CapabilityContacts,
	"calendars":        spec.CapabilityCalendars,
	"calendars:parse":  spec.CapabilityCalendarsParse,
	"availability":     spec.CapabilityAvailability,
	"principals":       spec.CapabilityPrincipals,
	"smimeverify":      spec.CapabilitySMIMEVerify,
	"blob":             spec.CapabilityBlob,
	"quota":            spec.CapabilityQuota,
	"sieve":            spec.CapabilitySieve,
	"mdn":              spec.CapabilityMDN,
}

// CapabilityAliases returns the short names a request may use in place of a
// capability URI, sorted.
func CapabilityAliases() []string { return aliasNames() }

// RequestName returns the name a request file gives its request, which is the file
// name with its extension removed.
func RequestName(path string) string {
	base := filepath.Base(path)
	if strings.HasSuffix(base, Extension) {
		return strings.TrimSuffix(base, Extension)
	}
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// ParseFile reads and checks the request in the file at path.
func (p *Parser) ParseFile(path string) (*Request, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return p.Parse(path, src)
}

// Parse checks the request in src, which came from the file at path. It reports
// every problem it finds rather than stopping at the first, so that a request can
// be corrected in one pass.
func (p *Parser) Parse(path string, src []byte) (*Request, error) {
	name := RequestName(path)
	if !isGoIdentifier(name) {
		return nil, ErrorList{{
			File: path,
			Msg:  fmt.Sprintf("request name %q, taken from the file name, is not a Go identifier", name),
			Hint: "name the file after the function to generate, as in ListInboxEmails" + Extension,
		}}
	}

	var f fileSyntax
	dec := json.NewDecoder(bytes.NewReader(src))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, ErrorList{{File: path, Msg: syntaxMessage(err)}}
	}

	c := &checker{
		spec:   p.Spec,
		file:   path,
		props:  p.Properties,
		params: newParamSet(),
		byID:   make(map[string]*Call),
		used:   make(map[string]bool),
	}
	q := &Request{Name: name, Path: path, Doc: f.Doc, CreatedIDs: f.CreatedIDs, Shape: shapeOf(src)}

	if len(f.MethodCalls) == 0 {
		c.errorf("methodCalls", "", "the request makes no method calls")
		return nil, c.errs
	}
	for i, raw := range f.MethodCalls {
		if call := c.methodCall(raw, fmt.Sprintf("methodCalls[%d]", i)); call != nil {
			q.Calls = append(q.Calls, call)
		}
	}

	q.Using = c.resolveUsing(f.Using, q.Calls)
	q.Params = c.params.all()
	q.Creations = c.creations
	if f.Returns != "" && f.CreatedIDs {
		c.errorf(ReturnsMember, "",
			"a request carrying %s returns every response, since the creation ids belong to the request rather than to any one call",
			CreatedIDsMember)
	}
	if f.Returns != "" {
		call, ok := c.byID[f.Returns]
		if !ok {
			c.errorf(ReturnsMember, "", "no method call has the id %q", f.Returns).
				hint(hintFor(f.Returns, c.callIDs()))
		}
		q.Returns = call
	}
	c.watch(q, f)
	c.pages(q, f)
	c.checkOptional(q)
	assignFieldNames(q)

	if len(c.errs) > 0 {
		return nil, c.errs
	}
	q.Repeats = repeatsOf(q.Calls)
	return q, nil
}

// checkOptional holds a parameter that may be left out to the one reading it
// has: this argument is not in the request. A parameter used in a second place
// would have to be there for that other use, and one the generated loop fills
// in is not the caller's to leave out at all.
func (c *checker) checkOptional(q *Request) {
	for _, p := range q.Params {
		if !p.Optional {
			continue
		}
		if len(p.Places) > 1 {
			c.errorf(p.Places[0], "use a parameter of its own for the value that is always there",
				"%q may be left out, so it stands for an argument that may not be there, but it is used again at %s",
				p.Name, strings.Join(p.Places[1:], ", "))
		}
		switch p {
		case q.WatchState:
			c.errorf(p.Places[0], "write it as {{"+p.Name+"}}",
				"the %s of a watched call is where the loop has reached, so it cannot be left out",
				SinceStateArgument)
		case q.PageStart:
			c.errorf(p.Places[0], "write it as {{"+p.Name+"}}",
				"the start of a paged call is where the next request begins, so it cannot be left out")
		}
	}
}

// watch checks the call a request says drives a watch, and records what the
// generated loop needs to follow it: which call reports the state, and which
// parameter carries it back in.
//
// A watched call is one that reports what changed since a state — a /changes
// call — because that is the only kind a loop can continue from. The server
// pushes only that a type has changed, not what changed, so the loop requests
// the changes, using the state the last answer reported.
func (c *checker) watch(q *Request, f fileSyntax) {
	if f.Watches == "" {
		return
	}
	call := c.loopedCall(WatchesMember, f.Watches)
	if call == nil {
		return
	}
	if !c.reportsChanges(call) {
		c.errorf(WatchesMember, "a watched call reports what changed since a state, as "+call.Method.DataType+"/changes does",
			"%s cannot be watched", call.Method.Name)
		return
	}
	c.checkLooping(f, loop{
		member: WatchesMember, request: "watching", call: "watched", maker: "a watch",
		reads: "the state it goes on from", id: f.Watches,
	})
	q.WatchState = c.loopParameter(q, call, WatchesMember, SinceStateArgument,
		"the "+SinceStateArgument+" of a watched call is the state the loop has reached")
	if _, referenced := call.Args.Find("#" + AccountIDArgument); referenced {
		c.errorf(WatchesMember, "",
			"the account of a watched call comes from an earlier call, and a watch has to know whose events to listen for before it makes any")
	}
	q.Watches = call
}

// pages checks the call a request says a pager advances, and records what the
// generated loop needs: which parameter says where the next request starts,
// and how the answer says where that is.
//
// Two kinds of call return part of an answer and say where the rest is. A
// /query returns a window of a longer list, and the next window starts after
// this one. A /changes reports what changed since a state, returning as many
// changes as the server chooses and reporting whether more remain.
func (c *checker) pages(q *Request, f fileSyntax) {
	if f.Pages == "" {
		return
	}
	call := c.loopedCall(PagesMember, f.Pages)
	if call == nil {
		return
	}

	var start string
	switch {
	case c.returnsWindow(call):
		q.PageKind, start = PageQuery, PositionArgument
	case c.reportsChanges(call):
		q.PageKind, start = PageChanges, SinceStateArgument
	default:
		c.errorf(PagesMember,
			"a paged call returns a window of a longer list, as "+call.Method.DataType+"/query does, or what changed since a state, as "+call.Method.DataType+"/changes does",
			"%s cannot be paged", call.Method.Name)
		return
	}
	if f.Watches != "" {
		c.errorf(PagesMember, "",
			"a watching request already asks again while the server says there is more, so it does not also take %s", PagesMember)
	}
	c.checkLooping(f, loop{
		member: PagesMember, request: "paged", call: "paged", maker: "a pager",
		reads: "where the next request starts", id: f.Pages,
	})
	q.PageStart = c.loopParameter(q, call, PagesMember, start,
		"the "+start+" of a paged call is where the next request starts")
	q.Pages = call
}

// loopedCall finds the call a request that is sent again and again names
// under member, reporting an id no call has.
func (c *checker) loopedCall(member, id string) *Call {
	call, ok := c.byID[id]
	if !ok {
		c.errorf(member, "", "no method call has the id %q", id).
			hint(hintFor(id, c.callIDs()))
		return nil
	}
	return call
}

// loop describes a request that is sent again and again, in the words its
// errors use: the member naming the call it follows, what such a request and
// such a call are called, what makes the many requests, and what each one
// reads from the response to the call to go on.
type loop struct {
	member, request, call, maker, reads, id string
}

// checkLooping reports what a request sent again and again cannot carry:
// creation ids, which belong to one request, and a response to return other
// than that of the call it follows, which is where it reads how to go on.
func (c *checker) checkLooping(f fileSyntax, l loop) {
	if f.CreatedIDs {
		c.errorf(l.member, "",
			"a %s request cannot carry creation ids: they belong to one request, and %s makes many", l.request, l.maker)
	}
	if f.Returns != "" && f.Returns != l.id {
		c.errorf(ReturnsMember, "leave "+ReturnsMember+" out, or name the "+l.call+" call",
			"a %s request cannot return only %q, since the loop reads %s out of the %q response",
			l.request, f.Returns, l.reads, l.id)
	}
}

// loopParameter returns the parameter an argument of the call a loop follows
// is given, which is where each request of the loop goes on from, and reports
// an argument left out or written as a value. why says what the argument is.
func (c *checker) loopParameter(q *Request, call *Call, member, argument, why string) *Param {
	value, given := call.Args.Find(argument)
	if param, ok := value.(*ParamRef); ok {
		return param.Param
	}
	where := fmt.Sprintf("%s.arguments.%s", callPath(q, call), argument)
	if !given {
		where = member
	}
	c.errorf(where, `write "`+argument+`": "{{`+argument+`}}"`, "%s, so it has to be a parameter", why)
	return nil
}

// returnsWindow reports whether a call answers with one window of a longer
// list and says where that window sits, which is what a pager walks. As with a
// /changes, the data model says so rather than the method name: a vendor
// extension declaring the standard methods for a type of its own is paged
// exactly as Email is.
func (c *checker) returnsWindow(call *Call) bool {
	if call.Method.DataType == "" {
		return false
	}
	args, err := c.spec.ArgumentsOf(call.Method.Name)
	if err != nil {
		return false
	}
	if _, ok := args.Field(PositionArgument); !ok {
		return false
	}
	resp, err := c.spec.ResponseOf(call.Method.Name)
	if err != nil {
		return false
	}
	_, hasPosition := resp.Field(PositionArgument)
	_, hasIDs := resp.Field(IDsProperty)
	return hasPosition && hasIDs
}

// reportsChanges reports whether a call answers with what changed since a
// state, which is what a loop can go on from. The data model says so rather
// than the method name: a vendor extension declaring the standard methods for
// a type of its own can be watched exactly as Email can.
func (c *checker) reportsChanges(call *Call) bool {
	if call.Method.DataType == "" {
		return false
	}
	args, err := c.spec.ArgumentsOf(call.Method.Name)
	if err != nil {
		return false
	}
	if _, ok := args.Field(SinceStateArgument); !ok {
		return false
	}
	resp, err := c.spec.ResponseOf(call.Method.Name)
	if err != nil {
		return false
	}
	_, hasState := resp.Field(NewStateProperty)
	_, hasMore := resp.Field(HasMoreChangesProperty)
	return hasState && hasMore
}

// callPath names a call the way a diagnostic about its arguments does.
func callPath(q *Request, call *Call) string {
	for i, c := range q.Calls {
		if c == call {
			return fmt.Sprintf("methodCalls[%d]", i)
		}
	}
	return "methodCalls"
}

// checker accumulates the problems found while checking one request file.
type checker struct {
	spec   *spec.Spec
	file   string
	errs   ErrorList
	params *paramSet
	byID   map[string]*Call
	order  []string

	// sent marks a request that has been sent, which RequestCheck holds to
	// the data model as it arrives. Its values are values: "{{x}}" in one is a
	// string like any other, and "@Summary" a string where a list of
	// properties belongs, rather than a parameter and a set of properties.
	sent bool

	// props are the named sets of properties a call may ask for instead of
	// listing them, and is nil where the project names none.
	props *PropertySets

	// scope is what the value being checked is checked within.
	scope

	// argumentValue says that the value about to be checked is a whole
	// argument of a method call, which is the one place a parameter may be
	// left out: leaving it out takes the argument with it. It is cleared as
	// soon as the value is reached, so that nothing nested inside inherits it.
	argumentValue bool

	// creations collects the creation ids the request invents, in the order they
	// were written, so that a caller reading a created record back has the
	// name in code rather than spelling it again.
	creations []string

	// used collects the capabilities the request turned out to need beyond those
	// its methods imply, for properties that belong to a specification other
	// than their type's own.
	used map[string]bool
}

// errorf records a problem and returns it, so that a hint can be chained on.
func (c *checker) errorf(where, hint, format string, args ...any) *Error {
	e := &Error{File: c.file, Where: where, Msg: fmt.Sprintf(format, args...), Hint: hint}
	c.errs = append(c.errs, e)
	return e
}

// hint attaches a suggestion to an error.
func (e *Error) hint(h string) *Error {
	if h != "" {
		e.Hint = h
	}
	return e
}

// callIDs returns the call ids seen so far, in order.
func (c *checker) callIDs() []string { return c.order }

// methodCall checks one entry of methodCalls: the [name, arguments, callId]
// triple of RFC 8620, Section 3.2.
func (c *checker) methodCall(raw json.RawMessage, where string) *Call {
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		c.errorf(where, "a method call is written as [name, arguments, callId]",
			"expected an array, found %s", jsonKind(raw))
		return nil
	}
	if len(parts) != 3 {
		c.errorf(where, "a method call is written as [name, arguments, callId]",
			"expected 3 elements, found %d", len(parts))
		return nil
	}

	var methodName, callID string
	if err := json.Unmarshal(parts[0], &methodName); err != nil {
		c.errorf(where+"[0]", "", "expected the method name as a string, found %s", jsonKind(parts[0]))
		return nil
	}
	if err := json.Unmarshal(parts[2], &callID); err != nil {
		c.errorf(where+"[2]", "", "expected the call id as a string, found %s", jsonKind(parts[2]))
		return nil
	}

	method, ok := c.spec.Method(methodName)
	if !ok {
		c.errorf(where+"[0]", hintFor(methodName, c.spec.MethodNames()), "unknown method %q", methodName)
		return nil
	}
	if callID == "" {
		c.errorf(where+"[2]", "", "the call id is empty")
		return nil
	}
	if prev, dup := c.byID[callID]; dup {
		c.errorf(where+"[2]", "", "call id %q is already used by the %s call", callID, prev.Method.Name)
		return nil
	}

	call := &Call{ID: callID, Method: method}
	c.byID[callID] = call
	c.order = append(c.order, callID)

	args, err := c.spec.ArgumentsOf(methodName)
	if err != nil {
		c.errorf(where, "", "%v", err)
		return call
	}
	call.Args = c.arguments(call, args, parts[1], where+".arguments")
	call.Properties = c.properties(call, where+".arguments")
	call.PropertiesUnknown = call.Properties == nil && call.Method.PropertiesArgument != "" &&
		!c.listedLiterally(call, call.Method.PropertiesArgument)
	call.NestedProperties = c.nestedProperties(call, where+".arguments")
	call.NestedPropertiesDefault = c.takesNestedDefaults(call)
	c.checkPropertySetUse(call, where+".arguments")
	return call
}

// propertySet resolves an argument written as a reference to a named set of
// properties, and reports whether the argument was one. The properties go into
// the request as the set spells them, so what reaches the server is the list
// the set holds and nothing else.
//
// Only the arguments that select properties may be written this way. Anywhere
// else a string beginning with "@" is a value in its own right, and is checked
// as one.
func (c *checker) propertySet(call *Call, name string, raw json.RawMessage, where string) (Node, bool) {
	if c.sent {
		return nil, false
	}
	nested := name == call.Method.NestedPropertiesArgument
	if name != call.Method.PropertiesArgument && !nested {
		return nil, false
	}
	text, isString := stringValue(raw)
	if !isString || !strings.HasPrefix(text, "@") {
		return nil, false
	}
	m := setPattern.FindStringSubmatch(text)
	if m == nil {
		c.errorf(where, "a set is named as @EmailSummary", "%q is not the name of a set of properties", text)
		return nil, true
	}
	set, known := c.props.Find(m[1])
	if !known {
		hint := hintFor(m[1], c.props.Names())
		if hint == "" {
			hint = "sets of properties are declared in " + PropertiesName + ", beside the requests"
		}
		c.errorf(where, hint, "no set of properties is named %q", m[1])
		return nil, true
	}

	want := call.Method.DataType
	if nested {
		want = call.Method.NestedType
	}
	if set.Type != want {
		c.errorf(where, "",
			"%s selects properties of %s, and %s of %s selects properties of %s",
			set.Name, set.Type, name, call.Method.Name, want)
		return nil, true
	}
	if nested {
		call.NestedPropertySet = set
	} else {
		call.PropertySet = set
	}
	return propertyArray(set.Properties()), true
}

// propertyArray renders a list of property names as the array the request
// sends, so that what goes on the wire is what a request writing the list out
// would have sent.
func propertyArray(props []string) *Array {
	raw, err := json.Marshal(props)
	if err != nil {
		return &Array{Raw: json.RawMessage("[]")}
	}
	arr := &Array{Raw: raw, Items: make([]Node, 0, len(props))}
	for _, name := range props {
		item, err := json.Marshal(name)
		if err != nil {
			continue
		}
		arr.Items = append(arr.Items, &Literal{JSON: item})
	}
	return arr
}

// hasID reports whether a data type has an id, which a set of it holds.
func (c *checker) hasID(typeName string) bool {
	o, ok := c.spec.Object(typeName)
	if !ok {
		return false
	}
	_, has := o.Field("id")
	return has
}

// checkPropertySetUse holds a call asking for a named set to the one thing that
// makes the set worth naming: that the type generated for it is the same
// wherever it is asked for.
//
// Narrowing the nested type changes the record type with it, since the fields
// referring to the nested type refer to the generated one instead. A set
// narrowed differently in two calls would be two shapes under one name, so a
// call that asks for a set spells out nothing else about the records. The
// method's defaults for the nested type are not the call's narrowing: the
// set's type holds the runtime's nested type, which describes them as well as
// any other.
func (c *checker) checkPropertySetUse(call *Call, where string) {
	// A set is one record type wherever it is asked for, holding the id a
	// /get returns whatever it is asked for, where its type has one. A method
	// that makes no such promise would be answered without the id the type
	// says is there. A set of a type with no id holds none, and any method may
	// ask for it.
	if call.PropertySet != nil && !call.Method.ReturnsID && c.hasID(call.PropertySet.Type) {
		c.errorf(fmt.Sprintf("%s.%s", where, call.Method.PropertiesArgument),
			"write the properties out in this call, leaving out the id, which it does not promise to return",
			"%s does not return the id of every record whatever it is asked for, as a /get does, so the set %s, which holds it, cannot describe what it returns",
			call.Method.Name, call.PropertySet.Name)
		return
	}
	// A set is written from the data type as it is, so it cannot hold a
	// property the method answers with differently: one returned as null,
	// or one that may be null though the type says it is not.
	if call.PropertySet != nil {
		for _, name := range call.PropertySet.Properties() {
			switch {
			case slices.Contains(call.Method.NullProperties, name):
				c.errorf(fmt.Sprintf("%s.%s", where, call.Method.PropertiesArgument),
					fmt.Sprintf("ask for a set without %s, or write the properties out in this call leaving it out", name),
					"%s returns %s as null whatever it is asked for, so the set %s, which holds it, cannot describe what it returns",
					call.Method.Name, name, call.PropertySet.Name)
				return
			case slices.Contains(call.Method.NullableProperties, name):
				c.errorf(fmt.Sprintf("%s.%s", where, call.Method.PropertiesArgument),
					"write the properties out in this call",
					"%s may return %s as null, though %s says it is not, so the set %s, which holds it, cannot describe what it returns",
					call.Method.Name, name, call.PropertySet.Type, call.PropertySet.Name)
				return
			}
		}
	}
	if call.PropertySet == nil || call.NestedProperties == nil || call.NestedPropertiesDefault {
		return
	}
	c.errorf(fmt.Sprintf("%s.%s", where, call.Method.NestedPropertiesArgument),
		"write the properties out in this call, or narrow nothing beside the set",
		"%s asks for the set %s and narrows %s as well, which would give %s a different shape here than where it is asked for on its own",
		call.Method.Name, call.PropertySet.Name, call.Method.NestedPropertiesArgument, call.PropertySet.Name)
}

// arguments checks the argument object of a method call. Only here, at the top
// level of the arguments, may a member name begin with "#" to mark a back
// reference.
func (c *checker) arguments(call *Call, argsType *spec.Object, raw json.RawMessage, where string) *Object {
	keys, err := objectKeys(raw)
	if err != nil {
		c.errorf(where, "", "expected an object of arguments, found %s", jsonKind(raw))
		return &Object{}
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		c.errorf(where, "", "expected an object of arguments, found %s", jsonKind(raw))
		return &Object{}
	}

	out := &Object{}
	seen := make(map[string]string, len(keys))
	for _, key := range keys {
		name := strings.TrimPrefix(key, "#")
		if prev, dup := seen[name]; dup {
			c.errorf(where+"."+key, "",
				"argument %q is already set by %q; an argument is either given directly or by a back reference, not both",
				name, prev)
			continue
		}
		seen[name] = key

		if name == CommentArgument {
			comment, ok := stringValue(members[key])
			if !ok {
				c.errorf(where+"."+key, "", "%s must be a string", CommentArgument)
				continue
			}
			call.Comment = comment
			continue
		}

		field, known := argsType.Field(name)
		if !known {
			if len(argsType.Fields) > 0 {
				c.errorf(where+"."+key, hintFor(name, argsType.PropertyNames()),
					"%s has no argument %q", call.Method.Name, name)
				continue
			}
			// The method takes whatever it is given, as Core/echo does, so
			// there is no declared type to check the value against.
			field = &spec.Field{Name: name, Type: spec.Any}
		}
		// An argument another specification adds needs its capability
		// however its value is given, by a back reference as well as written
		// out.
		c.useCapability(field)
		if key != name {
			ref := c.resultRef(call, field, members[key], where+"."+key)
			if ref != nil {
				out.Fields = append(out.Fields, ObjectField{Key: key, Value: ref})
			}
			continue
		}
		if node, isSet := c.propertySet(call, name, members[key], where+"."+key); isSet {
			if node != nil {
				out.Fields = append(out.Fields, ObjectField{Key: key, Value: node})
			}
			continue
		}
		saved := c.scope
		c.scope = c.scope.within(field, key)
		c.creationIDs = field.CreationIDs
		c.argumentValue = true
		node := c.value(field.ParsedType(), members[key], where+"."+key, field.Doc)
		c.scope = saved
		if ref, isParam := node.(*ParamRef); isParam && ref.Param.Optional && name == AccountIDArgument {
			c.errorf(where+"."+key, "leave "+AccountIDArgument+" out altogether, and it is filled in from the primary account",
				"%s cannot be left out on its own, since a method call is made against an account",
				AccountIDArgument)
		}
		out.Fields = append(out.Fields, ObjectField{Key: key, Value: node})
	}
	return out
}

// resultRef checks a back reference, as defined in RFC 8620, Section 3.7. It
// verifies that the referenced call comes earlier, that the method name matches
// the call it names, and that the value the path selects can stand in for the
// argument being filled.
func (c *checker) resultRef(call *Call, field *spec.Field, raw json.RawMessage, where string) *ResultRef {
	var ref jmapc.ResultReference
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ref); err != nil {
		c.errorf(where, `a back reference is written as {"resultOf": ..., "name": ..., "path": ...}`,
			"%s", syntaxMessage(err))
		return nil
	}

	from, ok := c.byID[ref.ResultOf]
	if !ok {
		c.errorf(where+".resultOf", hintFor(ref.ResultOf, c.callIDs()),
			"no earlier method call has the id %q", ref.ResultOf)
		return nil
	}
	if from == call {
		c.errorf(where+".resultOf", "", "a back reference cannot point at its own call")
		return nil
	}
	if ref.Name != from.Method.Name {
		c.errorf(where+".name", fmt.Sprintf("call %q invokes %s", ref.ResultOf, from.Method.Name),
			"the referenced call is %s, but the reference names %s", from.Method.Name, ref.Name)
		return nil
	}

	got, selected, err := c.spec.ResolvePathSelections(from.Method.Name, ref.Path)
	if err != nil {
		c.errorf(where+".path", propertyHint(err), "%v", err)
		return nil
	}
	c.checkFetched(from, selected, ref.Path, where+".path")
	want := field.ParsedType()
	if !assignable(got, want) {
		if assignable(withoutNull(got), want) {
			c.errorf(where, "",
				"argument %q of %s expects %s, but %s selects %s from the result of %s, which may be null where the argument does not accept it",
				field.Name, call.Method.Name, want, ref.Path, got, from.Method.Name)
			return nil
		}
		c.errorf(where, "",
			"argument %q of %s expects %s, but %s selects %s from the result of %s",
			field.Name, call.Method.Name, want, ref.Path, got, from.Method.Name)
		return nil
	}
	return &ResultRef{Argument: field.Name, Ref: ref, From: from}
}

// checkFetched holds a back reference to what the call it reads from fetches. A
// call that narrows its properties answers with those and no others, so a
// reference reading a property the call did not ask for reads nothing: the
// server resolves the pointer against the records it is sending, and finds the
// property missing.
//
// The data model alone cannot report this, since the property is a property of
// the type either way. It is the narrowing that takes it out of the answer, and
// the narrowing belongs to the call rather than to the type.
func (c *checker) checkFetched(from *Call, selected []spec.Selection, path, where string) {
	for _, sel := range selected {
		var fetched []string
		var argument string
		switch {
		case sel.Type == from.Method.DataType:
			fetched, argument = from.Properties, from.Method.PropertiesArgument
		case sel.Type == from.Method.NestedType:
			fetched, argument = from.NestedProperties, from.Method.NestedPropertiesArgument
		default:
			continue
		}
		if sel.Type == from.Method.DataType && slices.Contains(from.Method.NullProperties, sel.Property) {
			c.errorf(where, "",
				"%s selects %s from the %s call, which returns it as null whatever it is asked for",
				path, sel.Property, from.Method.Name)
			continue
		}
		if fetched == nil {
			// The call fetches every property of the type, or a list the
			// caller gives, which cannot be known here. Neither is a dynamic
			// property, a header field or the like, which comes back only
			// where it is named, nor one the method returns only where it is
			// named: every property is every other field.
			if !c.listedLiterally(from, argument) {
				continue
			}
			onlyWhenAsked := sel.Type == from.Method.DataType && slices.Contains(from.Method.OnlyWhenAsked, sel.Property)
			if !c.isDynamic(sel) && !onlyWhenAsked {
				continue
			}
		}
		// A /get answers with the id whether or not it was asked for, as
		// RFC 8620, Section 5.1 has it.
		if (sel.Property == "id" && from.Method.ReturnsID) || slices.Contains(fetched, sel.Property) ||
			slices.Contains(fetched, askedAs(sel)) {
			continue
		}
		c.errorf(where, fetchedHint(from, sel.Property, argument, fetched),
			"%s selects %s from the %s call, which does not fetch it",
			path, sel.Property, from.Method.Name)
	}
}

// askedAs returns the name a property is asked for by where that is not its own:
// the content of a blob is asked for as data, and comes back as data:asText or
// data:asBase64, RFC 9404, Section 4.2. It is empty for every other property.
func askedAs(sel spec.Selection) string {
	if sel.Type == "BlobData" && (sel.Property == "data:asText" || sel.Property == "data:asBase64") {
		return "data"
	}
	return ""
}

// isDynamic reports whether a selection reads a property a type has beyond its
// fields, which a /get returns only where it is asked for by name.
func (c *checker) isDynamic(sel spec.Selection) bool {
	o, ok := c.spec.Object(sel.Type)
	if !ok {
		return false
	}
	_, field := o.Field(sel.Property)
	return !field
}

// listedLiterally reports whether a call's argument selecting properties is
// left out or null, which asks for the type's fields, as against given by a
// parameter, whose list is the caller's and cannot be known.
func (c *checker) listedLiterally(call *Call, argument string) bool {
	if call.Args == nil || argument == "" {
		return true
	}
	// A back reference gives the list from another call's answer, which is
	// no more known here than a parameter's.
	if _, ref := call.Args.Find("#" + argument); ref {
		return false
	}
	node, given := call.Args.Find(argument)
	if !given {
		return true
	}
	lit, ok := node.(*Literal)
	return ok && string(lit.JSON) == "null"
}

// fetchedHint says where the missing property is added, which is the set where
// the call asks for one and the call itself otherwise. A call asking for a set
// of its records narrows nothing beside it, so a nested property it does not
// fetch is added only once the call writes its properties out.
func fetchedHint(from *Call, property, argument string, fetched []string) string {
	nested := argument == from.Method.NestedPropertiesArgument
	set := from.PropertySet
	if nested {
		set = from.NestedPropertySet
	}
	if set != nil {
		return fmt.Sprintf("add %q to the set %s, which call %q asks for", property, set.Name, from.ID)
	}
	if guess := nearest(property, fetched); guess != "" {
		return fmt.Sprintf("call %q fetches %q; did you mean that?", from.ID, guess)
	}
	if nested && from.PropertySet != nil {
		return fmt.Sprintf("write the properties of call %q out in place of the set %s, and add %q to its %s",
			from.ID, from.PropertySet.Name, property, argument)
	}
	return fmt.Sprintf("add %q to the %s of call %q", property, argument, from.ID)
}

// properties extracts the property names a /get call selects, when the request
// states them literally, and checks each one against the data type.
func (c *checker) properties(call *Call, where string) []string {
	if call.Method.PropertiesArgument == "" {
		return nil
	}
	// A call that leaves the properties out or null is answered with the
	// method's default set, which is every property for a /get and a list of
	// its own for Email/parse.
	if call.Method.DefaultProperties != nil && c.listedLiterally(call, call.Method.PropertiesArgument) {
		// The defaults are asked for as surely as a list written out, and
		// need the capabilities of their properties as one would.
		if dataType, ok := c.spec.Object(call.Method.DataType); ok {
			for _, name := range call.Method.DefaultProperties {
				if selected, _, err := checkProperty(dataType, name); err == nil {
					c.useCapability(selected)
				}
			}
		}
		return slices.Clone(call.Method.DefaultProperties)
	}
	if call.Args == nil {
		return nil
	}
	node, ok := call.Args.Find(call.Method.PropertiesArgument)
	if !ok {
		return nil
	}
	arr, ok := node.(*Array)
	if !ok {
		// The properties are a parameter or null, so the call may fetch
		// anything and the shared type is the only sound choice.
		return nil
	}
	dataType, ok := c.spec.Object(call.Method.DataType)
	if !ok {
		return nil
	}
	// An empty list asks for no properties: the id alone of a /get, which
	// returns it whatever it is asked for, and nothing of a method that
	// promises no id, as Email/parse does. It is kept as an empty slice rather
	// than nil, since nil is what says the call fetches everything.
	props := []string{}
	for i, item := range arr.Items {
		lit, ok := item.(*Literal)
		if !ok {
			return nil
		}
		var name string
		if err := json.Unmarshal(lit.JSON, &name); err != nil {
			return nil
		}
		selected, hint, err := checkProperty(dataType, name)
		if err != nil {
			c.errorf(fmt.Sprintf("%s.%s[%d]", where, call.Method.PropertiesArgument, i), hint, "%v", err)
			continue
		}
		if slices.Contains(call.Method.NullProperties, name) {
			c.errorf(fmt.Sprintf("%s.%s[%d]", where, call.Method.PropertiesArgument, i),
				fmt.Sprintf("leave %s out", name),
				"%s returns %s as null whatever it is asked for, so asking for it fetches nothing",
				call.Method.Name, name)
			continue
		}
		c.useCapability(selected)
		props = append(props, name)
	}
	return props
}

// nestedProperties extracts the property names selected for a type nested
// inside the records, and checks each one against that type. bodyProperties is
// the only such argument: it narrows the body parts of an Email rather than the
// Email itself.
func (c *checker) nestedProperties(call *Call, where string) []string {
	if call.Method.NestedPropertiesArgument == "" {
		return nil
	}
	// A call that leaves the nested properties out or null is answered with
	// the method's default set for the nested records it fetches, as a call
	// leaving out its properties is with the method's default set of those.
	if c.takesNestedDefaults(call) {
		if nested, ok := c.spec.Object(call.Method.NestedType); ok {
			for _, name := range call.Method.DefaultNestedProperties {
				if selected, _, err := checkProperty(nested, name); err == nil {
					c.useCapability(selected)
				}
			}
		}
		return slices.Clone(call.Method.DefaultNestedProperties)
	}
	if call.Args == nil {
		return nil
	}
	node, ok := call.Args.Find(call.Method.NestedPropertiesArgument)
	if !ok {
		return nil
	}
	arr, ok := node.(*Array)
	if !ok {
		return nil
	}
	nested, ok := c.spec.Object(call.Method.NestedType)
	if !ok {
		return nil
	}
	props := []string{}
	for i, item := range arr.Items {
		lit, ok := item.(*Literal)
		if !ok {
			return nil
		}
		var name string
		if err := json.Unmarshal(lit.JSON, &name); err != nil {
			return nil
		}
		selected, hint, err := checkProperty(nested, name)
		if err != nil {
			c.errorf(fmt.Sprintf("%s.%s[%d]", where, call.Method.NestedPropertiesArgument, i), hint, "%v", err)
			continue
		}
		c.useCapability(selected)
		props = append(props, name)
	}
	return props
}

// takesNestedDefaults reports whether a call is answered with the method's
// default set for its nested records, which it is when it leaves the nested
// properties out or null and may fetch nested records at all.
func (c *checker) takesNestedDefaults(call *Call) bool {
	return call.Method.NestedPropertiesArgument != "" && call.Method.DefaultNestedProperties != nil &&
		c.listedLiterally(call, call.Method.NestedPropertiesArgument) && c.fetchesNested(call)
}

// fetchesNested reports whether a call may fetch a property of its records that
// holds the nested type, as textBody holds body parts. One that cannot has no
// nested records for the default set to describe.
func (c *checker) fetchesNested(call *Call) bool {
	if call.Properties == nil {
		return true
	}
	dataType, ok := c.spec.Object(call.Method.DataType)
	if !ok {
		return false
	}
	for _, name := range call.Properties {
		if f, ok := dataType.Field(name); ok && mentions(f.ParsedType(), call.Method.NestedType) {
			return true
		}
	}
	return false
}

// mentions reports whether t is the type named name or holds it.
func mentions(t *spec.Type, name string) bool {
	if t == nil {
		return false
	}
	if t.Name == name {
		return true
	}
	if mentions(t.Elem, name) || mentions(t.Key, name) || mentions(t.Value, name) {
		return true
	}
	for _, m := range t.Union {
		if mentions(m, name) {
			return true
		}
	}
	return false
}

// resolveUsing returns the capability URIs the request should declare, either
// checking the ones the request states or deriving them from the methods called.
func (c *checker) resolveUsing(declared []string, calls []*Call) []string {
	needed := map[string]bool{spec.CapabilityCore: true}
	for _, call := range calls {
		if call.Method.Capability != "" {
			needed[call.Method.Capability] = true
		}
	}
	for uri := range c.used {
		needed[uri] = true
	}
	if len(declared) == 0 {
		return sortedCapabilities(needed)
	}
	have := make(map[string]bool, len(declared))
	out := make([]string, 0, len(declared))
	for i, u := range declared {
		uri, ok := capabilityAliases[u]
		if !ok {
			uri = u
		}
		if !strings.HasPrefix(uri, "urn:") {
			c.errorf(fmt.Sprintf("using[%d]", i), hintFor(u, aliasNames()),
				"%q is not a capability URI", u)
			continue
		}
		have[uri] = true
		out = append(out, uri)
	}
	for _, call := range calls {
		if cap := call.Method.Capability; cap != "" && !have[cap] {
			c.errorf("using", fmt.Sprintf("add %q to using", cap),
				"%s needs the capability %s, which the request does not declare", call.Method.Name, cap)
			have[cap] = true
		}
	}
	for _, uri := range sortedKeys(c.used) {
		if !have[uri] {
			c.errorf("using", fmt.Sprintf("add %q to using", uri),
				"the request uses properties from %s, which it does not declare", uri)
			have[uri] = true
		}
	}
	return out
}

// useCapability records that the request touched a property belonging to a
// specification other than its type's own.
func (c *checker) useCapability(f *spec.Field) {
	if f != nil && f.Capability != "" {
		c.used[f.Capability] = true
	}
}

// sortedKeys returns a map's keys in a stable order, so that two runs report
// the same thing.
func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sortStrings(out)
	return out
}

// sortedCapabilities returns the capability URIs in a stable order, with the
// core capability first because every request depends on it.
func sortedCapabilities(set map[string]bool) []string {
	out := []string{spec.CapabilityCore}
	var rest []string
	for uri := range set {
		if uri != spec.CapabilityCore {
			rest = append(rest, uri)
		}
	}
	sortStrings(rest)
	return append(out, rest...)
}

// aliasNames returns the short capability names a request may use.
func aliasNames() []string {
	out := make([]string, 0, len(capabilityAliases))
	for name := range capabilityAliases {
		out = append(out, name)
	}
	sortStrings(out)
	return out
}

// isGoIdentifier reports whether s can be used as an exported Go identifier.
var goIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func isGoIdentifier(s string) bool { return goIdentifier.MatchString(s) }

// syntaxMessage renders a JSON decoding error without the "json:" prefix and
// the Go type names that mean nothing to someone reading a request file.
func syntaxMessage(err error) string {
	msg := err.Error()
	msg = strings.TrimPrefix(msg, "json: ")
	if i := strings.Index(msg, " in Go struct field"); i >= 0 {
		msg = msg[:i]
	}
	msg = strings.ReplaceAll(msg, "request.fileSyntax", "the request")
	msg = strings.ReplaceAll(msg, "jmapc.ResultReference", "the back reference")
	return msg
}
