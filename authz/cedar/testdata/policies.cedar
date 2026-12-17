// The shared authztest model. A resource names who holds each role on it in a set attribute
// named after the role (admin, reader) and its parent in the attribute parent. A set may hold
// users and teams; "principal in" also matches a user through the Team parents the engine adds.

// admin grants connection.read and connection.write on the resource and on its children.
@id("admin")
permit (principal, action in [Action::"connection.read", Action::"connection.write"], resource)
when { resource has admin && principal in resource.admin };

@id("admin-inherited")
permit (principal, action in [Action::"connection.read", Action::"connection.write"], resource)
when { resource has parent && resource.parent has admin && principal in resource.parent.admin };

// reader grants connection.read and group.read on the resource, and connection.read on its children.
@id("reader")
permit (principal, action in [Action::"connection.read", Action::"group.read"], resource)
when { resource has reader && principal in resource.reader };

@id("reader-inherited")
permit (principal, action == Action::"connection.read", resource)
when { resource has parent && resource.parent has reader && principal in resource.parent.reader };

// A global role from the subject's roles property, such as Role::"superuser", reaches everything.
@id("superuser")
permit (principal in Role::"superuser", action, resource);
