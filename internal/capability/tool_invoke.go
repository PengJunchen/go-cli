package capability

// ToolInvokeName is the provider-facing gateway for discovered tools.
const ToolInvokeName = "tool_invoke"

// ToolInvokeArguments wraps the host-resolved target and its original arguments
// for presentation in the model's tool-call history.
func ToolInvokeArguments(name string, arguments any) map[string]any {
	return map[string]any{"name": name, "arguments": arguments}
}
