module github.com/tradalab/scorix/authz/casbin

go 1.27.0

require (
	github.com/casbin/casbin/v3 v3.12.0
	github.com/tradalab/scorix v0.0.0-00010101000000-000000000000
)

require (
	github.com/bmatcuk/doublestar/v4 v4.6.1 // indirect
	github.com/casbin/govaluate v1.10.1-0.20261119145852-7973ae37dc38 // indirect
	github.com/google/uuid v1.6.0 // indirect
	google.golang.org/protobuf v1.36.11 // indirect
)

replace github.com/tradalab/scorix => ../..
