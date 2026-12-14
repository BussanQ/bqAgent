package runtime

import (
	"strings"

	"bqagent/internal/agent"
	"bqagent/internal/tools"
)

const askModeSystemPrompt = `# Ask mode

The current conversation is in Ask mode. Provide read-only question answering and analysis only.
You may inspect workspace files and retrieve information with the available read-only tools. Do not modify, create, rename, or delete files; do not execute shell commands; do not install anything; do not change memory; and do not start or control external coding agents or subagents.
If the user asks you to make a change or execute a command, explain that Ask mode is read-only and ask them to switch to Run mode with /run before repeating the request.`

func PromptForMode(prompt agent.PromptSnapshot, readOnly bool) agent.PromptSnapshot {
	if !readOnly {
		return prompt
	}
	stable := strings.TrimSpace(prompt.Stable)
	if stable != "" {
		stable += "\n\n"
	}
	stable += askModeSystemPrompt
	return agent.NewFrozenPromptSnapshot(stable, prompt.SessionContext)
}

func ToolsForMode(readOnly bool, definitions []tools.Definition, functions map[string]tools.Function) ([]tools.Definition, map[string]tools.Function) {
	if !readOnly {
		return definitions, functions
	}
	filteredDefinitions := make([]tools.Definition, 0, len(definitions))
	for _, definition := range definitions {
		if tools.AccessFor(definition.Function.Name).ReadOnly {
			filteredDefinitions = append(filteredDefinitions, definition)
		}
	}
	filteredFunctions := make(map[string]tools.Function, len(definitions))
	for name, function := range functions {
		if tools.AccessFor(name).ReadOnly {
			filteredFunctions[name] = function
		}
	}
	return filteredDefinitions, filteredFunctions
}
