package identity

// Stores are the identity stores one database keeps beside its AccountStore.
type Stores struct {
	Teams    TeamStore
	Bindings RoleBindingStore
	MFA      MFAStore
	Tokens   TokenStore
	Audit    AuditStore
	Passkeys PasskeyStore
	Outbox   Outbox
	Pending  PendingStore
	Serial   Serializer
	Notices  NoticeStore
}
