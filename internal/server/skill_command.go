package server

import (
	"encoding/json"
	"fmt"
	"strings"

	"bqagent/internal/workspace"
)

type skillInvocation struct {
	Skill workspace.Skill
	Args  string
}

func (service *Service) rewriteSkillInvocation(message string) (string, *skillInvocation, error) {
	message = strings.TrimSpace(message)
	token, rest := splitFirstToken(message)
	if token == "" {
		return message, nil, nil
	}

	ws := &workspace.Workspace{Root: service.workspaceRoot, GlobalAgentDir: service.agentDir}
	var skill workspace.Skill
	var args string
	if token == "/skill" {
		skillToken, skillArgs := splitFirstToken(rest)
		if skillToken == "" {
			return "", nil, fmt.Errorf("skill name is required after /skill")
		}
		resolved, handled, err := ws.ResolveSkill(skillToken)
		if err != nil {
			return "", nil, err
		}
		if !handled {
			return "", nil, fmt.Errorf("skill %q not found", skillToken)
		}
		skill = resolved
		args = skillArgs
	} else {
		if strings.HasPrefix(token, "/") {
			return message, nil, nil
		}
		resolved, handled, err := ws.ResolveSkill(token)
		if err != nil {
			return "", nil, err
		}
		if !handled {
			return message, nil, nil
		}
		skill = resolved
		args = rest
	}

	skillID, _ := json.Marshal(skill.ID)
	skillPath, _ := json.Marshal(skill.Path)
	original, _ := json.Marshal(message)
	arguments, _ := json.Marshal(strings.TrimSpace(args))
	rewritten := fmt.Sprintf(`<skill_invocation>
The user explicitly selected workspace skill %s.

Required first action: call read_file with exactly:
{"path": %s}

Do not answer, call another tool, or act on the task before that read_file call succeeds.
After reading the complete file, follow its instructions for the user's task.

Original user entry: %s
User task arguments: %s
</skill_invocation>`, skillID, skillPath, original, arguments)
	return rewritten, &skillInvocation{Skill: skill, Args: strings.TrimSpace(args)}, nil
}

func splitFirstToken(message string) (string, string) {
	message = strings.TrimSpace(message)
	if message == "" {
		return "", ""
	}
	for index, r := range message {
		if index > 0 && strings.ContainsRune(" \t\n\r", r) {
			return message[:index], strings.TrimSpace(message[index:])
		}
	}
	return message, ""
}
