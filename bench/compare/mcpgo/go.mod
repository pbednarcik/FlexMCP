module github.com/pbednarcik/flexmcp/bench/compare/mcpgo

go 1.27.2

toolchain go1.27.4

require (
	github.com/mark3labs/mcp-go v1.6.0
	github.com/pbednarcik/flexmcp/bench/compare/harness v0.0.0
)

require (
	github.com/google/jsonschema-go v0.4.3 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/santhosh-tekuri/jsonschema/v6 v6.0.3 // indirect
	github.com/spf13/cast v1.10.0 // indirect
	github.com/yosida95/uritemplate/v3 v3.0.2 // indirect
	golang.org/x/text v0.44.0 // indirect
)

replace github.com/pbednarcik/flexmcp/bench/compare/harness => ../harness
