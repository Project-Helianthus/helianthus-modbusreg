package driver

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"time"

	semdriver "github.com/Project-Helianthus/helianthus-semreg/semreg/v1/driver"
)

// NativeReply declares the reply of one native method. Owner, Schema and Version are the native contract
// that a Portal page names, and Method is the member that serves the reply.
type NativeReply struct {
	Owner   semdriver.DriverKind
	Method  semdriver.MemberID
	Schema  semdriver.SchemaRef
	Version string
	Members []NativeReplyMember
}

// NativeReplyMember declares one field of a reply. Path is its JSON path, where the field of an array's
// element follows the name of the array: children.unit. Type is its JSON type: string, boolean, integer,
// array or object. Items is the type of an array's elements. An Optional field can be absent from the
// object that holds it. The fields of an element are declared whether or not a reply has an element.
type NativeReplyMember struct {
	Path     string
	Type     string
	Items    string
	Optional bool
}

// Member returns the declaration of the field at a path.
func (r NativeReply) Member(path string) (NativeReplyMember, bool) {
	index := slices.IndexFunc(r.Members, func(member NativeReplyMember) bool { return member.Path == path })
	if index < 0 {
		return NativeReplyMember{}, false
	}
	return r.Members[index], true
}

// NativeReply returns the declared reply of a native contract. It needs no planned or started instance,
// invokes no method and sends nothing. A contract whose reply is not declared returns false.
func (*Factory) NativeReply(owner semdriver.DriverKind, schema semdriver.SchemaRef, version string) (NativeReply, bool) {
	reply := huaweiStatusMethod.reply()
	if owner != reply.Owner || schema != reply.Schema || version != reply.Version {
		return NativeReply{}, false
	}
	return reply, true
}

// retainedMethod is a method that answers from retained state with a T. The registration and the
// declaration share T, so a reply cannot differ from what is declared.
type retainedMethod[T any] struct {
	local   semdriver.MemberID
	schema  semdriver.SchemaRef
	version string
}

func (m retainedMethod[T]) register(registry semdriver.NativeRegistry, read func(context.Context) (T, error)) error {
	return registerRetainedStatus(registry, m.local, m.schema, func(ctx context.Context) (any, error) { return read(ctx) })
}

func (m retainedMethod[T]) reply() NativeReply {
	return NativeReply{Owner: modbusKind, Method: m.local, Schema: m.schema, Version: m.version,
		Members: nativeReplyMembers("", reflect.TypeFor[T]())}
}

// nativeReplyMembers lists the JSON fields of a struct in their order, each array of objects followed by
// the fields of its element.
func nativeReplyMembers(prefix string, object reflect.Type) []NativeReplyMember {
	var members []NativeReplyMember
	for index := range object.NumField() {
		field := object.Field(index)
		name, option, _ := strings.Cut(field.Tag.Get("json"), ",")
		member := NativeReplyMember{Path: prefix + name, Type: nativeReplyType(field.Type), Optional: option == "omitempty"}
		if member.Type == "array" {
			member.Items = nativeReplyType(field.Type.Elem())
		}
		members = append(members, member)
		if member.Items == "object" {
			members = append(members, nativeReplyMembers(member.Path+".", field.Type.Elem())...)
		}
	}
	return members
}

func nativeReplyType(value reflect.Type) string {
	if value == reflect.TypeFor[time.Time]() {
		return "string"
	}
	switch value.Kind() {
	case reflect.String:
		return "string"
	case reflect.Bool:
		return "boolean"
	case reflect.Uint8, reflect.Uint64:
		return "integer"
	case reflect.Slice:
		return "array"
	case reflect.Struct:
		return "object"
	}
	return ""
}
