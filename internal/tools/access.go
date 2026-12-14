package tools

// Access describes the resource a tool can affect. Unregistered extensions,
// including MCP tools, have no read-only guarantee and must run in order.
type Access struct {
	Resource string
	ReadOnly bool
}

func AccessFor(name string) Access {
	switch name {
	case "read_file", "grep", "glob":
		return Access{"workspace", true}
	case "web_fetch", "web_search":
		return Access{"web", true}
	case "write_file", "edit_file", "install_skill", "bash", "bash_wait", "bash_kill":
		return Access{"workspace", false}
	case "memory", "mem_save":
		return Access{"memory", false}
	case "task_update", "task_scope", "consult_group_agent":
		return Access{"session", false}
	default:
		return Access{"unknown", false}
	}
}
