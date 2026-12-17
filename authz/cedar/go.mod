module github.com/tradalab/scorix/authz/cedar

go 1.27.0

require (
	github.com/cedar-policy/cedar-go v1.9.4
	github.com/tradalab/scorix v0.0.0-00010101000000-000000000000
)

require (
	github.com/go-json-experiment/json v1.27.2 // indirect
	golang.org/x/exp v0.0.0-20260410095643-746e56fc9e2f // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)

replace github.com/tradalab/scorix => ../..
