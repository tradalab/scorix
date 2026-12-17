# The authztest shared model: ana is admin on connection:a, bo is reader on group:g which
# holds connection:b, and cy holds nothing. Input is an authz.Request.
package scorix.authz

roles := {
	"admin": {"connection.read", "connection.write"},
	"reader": {"connection.read", "group.read"},
}

grants := [
	{"subject": "user:ana", "role": "admin", "resource": "connection:a"},
	{"subject": "user:bo", "role": "reader", "resource": "group:g"},
]

parents := {"connection:b": "group:g"}

subject := concat(":", [input.subject.type, input.subject.id])

# Resources, as "<type>:<id>", on which the subject holds a role granting the action.
held contains g.resource if {
	some g in grants
	g.subject == subject
	input.action in roles[g.role]
}

resource := concat(":", [input.resource.type, input.resource.id])

default allow := false

allow if resource in held

allow if parents[resource] in held

# Ids of the resources of input.resource.type the subject may take the action on.
visible contains id if {
	some r in held
	[t, id] := split(r, ":")
	t == input.resource.type
}

visible contains id if {
	some child, parent in parents
	parent in held
	[t, id] := split(child, ":")
	t == input.resource.type
}

# The listing filter: input.row is the unknown row, so row.id becomes the id column.

# METADATA
# scope: document
# compile:
#   unknowns: [input.row]
include if input.row.id in visible
