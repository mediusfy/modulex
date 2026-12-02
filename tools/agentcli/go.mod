module github.com/mediusfy/modulex/tools/agentcli

go 1.26.0

require (
	github.com/mediusfy/modulex v0.0.0
	github.com/mediusfy/modulex/tools/modboundary v0.0.0
	github.com/mediusfy/modulex/tools/scaffold v0.0.0
	golang.org/x/tools v0.52.0
)

require (
	github.com/bmatcuk/doublestar/v4 v4.10.7 // indirect
	golang.org/x/mod v0.42.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

replace github.com/mediusfy/modulex => ../..

replace github.com/mediusfy/modulex/tools/modboundary => ../modboundary

replace github.com/mediusfy/modulex/tools/scaffold => ../scaffold
