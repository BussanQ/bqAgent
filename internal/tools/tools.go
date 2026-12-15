package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	appmemory "bqagent/internal/memory"
)

type JSONSchemaProperty struct {
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

type JSONSchema struct {
	Type       string                        `json:"type"`
	Properties map[string]JSONSchemaProperty `json:"properties"`
	Required   []string                      `json:"required,omitempty"`
}

type FunctionDefinition struct {
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Parameters  JSONSchema `json:"parameters"`
	// RawParameters, when set, is sent to the model as the "parameters" JSON
	// schema verbatim instead of the structured Parameters field. It lets MCP
	// tools (whose input schemas are arbitrary nested JSON) pass through
	// unchanged. Builtin tools leave it nil and keep using Parameters.
	RawParameters json.RawMessage `json:"-"`
}

// MarshalJSON emits "parameters" from RawParameters when present, otherwise
// from the structured Parameters. This is the only place tool serialization
// diverges between builtin and MCP-sourced definitions.
func (f FunctionDefinition) MarshalJSON() ([]byte, error) {
	type alias struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	}
	out := alias{Name: f.Name, Description: f.Description}
	if len(f.RawParameters) > 0 {
		out.Parameters = f.RawParameters
	} else {
		encoded, err := json.Marshal(f.Parameters)
		if err != nil {
			return nil, err
		}
		out.Parameters = encoded
	}
	return json.Marshal(out)
}

type Definition struct {
	Type     string             `json:"type"`
	Function FunctionDefinition `json:"function"`
}

type Function func(ctx context.Context, args map[string]any) (string, error)

type Options struct {
	WorkspaceRoot      string
	AgentDir           string
	BashOutputMaxBytes int64
	ReadFileMaxBytes   int64
	SearchProvider     string
	SearchAPIKey       string
	SearchBaseURL      string
	MemoryDir          string
	MemoryStore        *appmemory.Store
	GlobalMemoryStore  *appmemory.Store
	// ExtraDefinitions / ExtraFunctions let an outside package (e.g. MCP) inject
	// additional tools into the catalog without tools importing it. Builtin
	// tools win on name conflict.
	ExtraDefinitions []Definition
	ExtraFunctions   map[string]Function
}

type Catalog struct {
	definitions []Definition
	functions   map[string]Function
}

func Definitions() []Definition {
	return configuredSearchDefinitions(cloneDefinitions(builtinDefinitions()), searchAPIKeyFromEnv())
}

func configuredSearchDefinitions(definitions []Definition, apiKey string) []Definition {
	if strings.TrimSpace(apiKey) == "" {
		return slices.DeleteFunc(definitions, func(definition Definition) bool {
			return definition.Function.Name == "web_search"
		})
	}
	return definitions
}

func Registry() map[string]Function {
	return RegistryWithOptions(Options{})
}

func RegistryWithOptions(options Options) map[string]Function {
	searchProvider := firstConfigured(options.SearchProvider, searchProviderFromEnv())
	searchAPIKey := firstConfigured(options.SearchAPIKey, searchAPIKeyFromEnv())
	searchBaseURL := firstConfigured(options.SearchBaseURL, searchBaseURLFromEnv())
	skillRoot := options.WorkspaceRoot
	if strings.TrimSpace(options.AgentDir) != "" {
		skillRoot = filepath.Dir(options.AgentDir)
	}
	registry := map[string]Function{
		"bash":          ExecuteBashInDirWithMaxOutput(options.WorkspaceRoot, options.BashOutputMaxBytes),
		"bash_wait":     BashWait,
		"bash_kill":     BashKill,
		"read_file":     ReadFileFromWorkspaceAndAgent(options.WorkspaceRoot, options.AgentDir, options.ReadFileMaxBytes),
		"write_file":    WriteFileToRoot(options.WorkspaceRoot),
		"edit_file":     EditFileInRoot(options.WorkspaceRoot),
		"grep":          GrepInRoot(options.WorkspaceRoot),
		"glob":          GlobInRoot(options.WorkspaceRoot),
		"web_search":    WebSearchWithProviderConfig(searchProvider, searchAPIKey, searchBaseURL),
		"web_fetch":     WebFetch,
		"install_skill": InstallSkillToRoots(skillRoot, options.WorkspaceRoot),
		"mem_save":      MemSaveInDir(options.MemoryDir),
	}
	if options.MemoryStore != nil {
		registry["memory"] = StructuredMemory(options.MemoryStore, options.GlobalMemoryStore)
		registry["mem_save"] = StructuredMemSave(options.MemoryStore)
	}
	for name, function := range options.ExtraFunctions {
		if _, exists := registry[name]; exists {
			continue // builtin tools win on name conflict
		}
		registry[name] = function
	}
	if searchAPIKey == "" {
		delete(registry, "web_search")
	}
	return registry
}

func firstConfigured(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func NewCatalog(options Options) Catalog {
	// Start with all builtins: an explicit key can enable search even when the
	// environment has none, and disabled builtin names remain reserved.
	definitions := cloneDefinitions(builtinDefinitions())
	if options.MemoryStore != nil {
		definitions = append(definitions, StructuredMemoryDefinition())
	}
	existing := make(map[string]struct{}, len(definitions))
	for _, definition := range definitions {
		existing[definition.Function.Name] = struct{}{}
	}
	if options.MemoryStore != nil {
		// Structured memory supersedes mem_save. The name stays reserved and
		// callable for older sessions, but is not offered to the model.
		definitions = slices.DeleteFunc(definitions, func(definition Definition) bool {
			return definition.Function.Name == "mem_save"
		})
	}
	for _, definition := range options.ExtraDefinitions {
		if _, clash := existing[definition.Function.Name]; clash {
			continue // builtin tools win on name conflict
		}
		definitions = append(definitions, definition)
		existing[definition.Function.Name] = struct{}{}
	}
	return Catalog{
		definitions: configuredSearchDefinitions(definitions, firstConfigured(options.SearchAPIKey, searchAPIKeyFromEnv())),
		functions:   RegistryWithOptions(options),
	}
}

func (catalog Catalog) Definitions() []Definition {
	return cloneDefinitions(catalog.definitions)
}

func (catalog Catalog) Registry() map[string]Function {
	cloned := make(map[string]Function, len(catalog.functions))
	for name, function := range catalog.functions {
		cloned[name] = function
	}
	return cloned
}

// WebSearchDefinition is also used when the agent enables provider-native search
// without a standalone search API key.
func WebSearchDefinition() Definition {
	return Definition{
		Type: "function",
		Function: FunctionDefinition{
			Name:        "web_search",
			Description: "Search the web for up-to-date information using available search backends. Returns source URLs; cite the relevant sources in your answer.",
			Parameters: JSONSchema{
				Type:       "object",
				Properties: map[string]JSONSchemaProperty{"query": {Type: "string", Description: "The search query"}},
				Required:   []string{"query"},
			},
		},
	}
}

func builtinDefinitions() []Definition {
	return []Definition{
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "bash",
				Description: "Execute a bash command when it verifies or produces information needed for the task. Captured combined stdout/stderr is byte-capped; when over budget the head and tail are kept with a truncation note in between. If the command is still running after the yield timeout (30s by default), it keeps running in the background and a JSON result with status \"running\" and a job_id is returned; that is not a success. Use bash_wait to wait for it and bash_kill to stop it. Jobs do not survive the current turn.",
				Parameters: JSONSchema{
					Type: "object",
					Properties: map[string]JSONSchemaProperty{
						"command": {Type: "string"},
					},
					Required: []string{"command"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "bash_wait",
				Description: "Wait for a running bash job (identified by job_id) to finish and return its status and output. Returns status \"running\" again if it is still running after wait_seconds; a running job is not a success. Jobs only exist within the current turn.",
				Parameters: JSONSchema{
					Type: "object",
					Properties: map[string]JSONSchemaProperty{
						"job_id":       {Type: "string", Description: "The job_id returned by bash"},
						"wait_seconds": {Type: "integer", Description: "Optional seconds to wait, 0 to 300; defaults to 30. 0 checks the status without waiting."},
					},
					Required: []string{"job_id"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "bash_kill",
				Description: "Kill a running bash job (identified by job_id) and return its final status and output. Jobs are never killed automatically for lack of progress; kill one only when it is no longer needed.",
				Parameters: JSONSchema{
					Type: "object",
					Properties: map[string]JSONSchemaProperty{
						"job_id": {Type: "string", Description: "The job_id returned by bash"},
					},
					Required: []string{"job_id"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "read_file",
				Description: "Read a workspace file by path. For a known path, call read_file first. Use glob or grep to locate it only if the path is unknown or missing. Relative paths start at the workspace root. Absolute paths are accepted only when they are inside the workspace. Optionally pass offset and limit. Returned content is byte-capped and ends with a truncation marker when over budget. PNG, JPEG, GIF and WebP files (up to 5 MB) are attached as images in the next user message so you can inspect them.",
				Parameters: JSONSchema{
					Type: "object",
					Properties: map[string]JSONSchemaProperty{
						"path":   {Type: "string"},
						"offset": {Type: "string", Description: "Optional 1-based start line"},
						"limit":  {Type: "string", Description: "Optional number of lines to read"},
					},
					Required: []string{"path"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "write_file",
				Description: "Write a workspace file using a workspace-relative path (overwrites the whole file). Absolute paths outside the workspace are rejected. Prefer edit_file for partial changes.",
				Parameters: JSONSchema{
					Type: "object",
					Properties: map[string]JSONSchemaProperty{
						"path":    {Type: "string"},
						"content": {Type: "string"},
					},
					Required: []string{"path", "content"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "edit_file",
				Description: "Replace an exact string in a workspace file using a workspace-relative path. old_string must match exactly once unless replace_all is true.",
				Parameters: JSONSchema{
					Type: "object",
					Properties: map[string]JSONSchemaProperty{
						"path":        {Type: "string"},
						"old_string":  {Type: "string", Description: "Exact text to replace (include surrounding context to make it unique)"},
						"new_string":  {Type: "string", Description: "Replacement text"},
						"replace_all": {Type: "string", Description: "Optional true/false; replace every occurrence. Defaults to false."},
					},
					Required: []string{"path", "old_string", "new_string"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "grep",
				Description: "Search workspace file contents by Go regular expression. Use a workspace-relative path when provided. Returns path:line:text and skips .git and binary files.",
				Parameters: JSONSchema{
					Type: "object",
					Properties: map[string]JSONSchemaProperty{
						"pattern":     {Type: "string", Description: "Go regexp to search for"},
						"path":        {Type: "string", Description: "Optional file or directory to search (defaults to the workspace root)"},
						"glob":        {Type: "string", Description: "Optional filename filter, e.g. *.go"},
						"ignore_case": {Type: "string", Description: "Optional true/false for case-insensitive search"},
						"max_results": {Type: "string", Description: "Optional cap on the number of matching lines"},
					},
					Required: []string{"pattern"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "glob",
				Description: "Find workspace files by a relative glob pattern (supports ** and brace alternatives, e.g. **/*.{go,md}). Returns workspace-relative paths; reuse those paths in file tools. If no files match, change the pattern or use another exploration tool instead of repeating the same call.",
				Parameters: JSONSchema{
					Type: "object",
					Properties: map[string]JSONSchemaProperty{
						"pattern": {Type: "string", Description: "Glob pattern, e.g. **/*.go or **/*.{go,md}"},
						"path":    {Type: "string", Description: "Optional base directory (defaults to the workspace root)"},
					},
					Required: []string{"pattern"},
				},
			},
		},
		WebSearchDefinition(),
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "web_fetch",
				Description: "Fetch content from a web URL",
				Parameters: JSONSchema{
					Type: "object",
					Properties: map[string]JSONSchemaProperty{
						"url":          {Type: "string", Description: "The URL to fetch"},
						"extract_mode": {Type: "string", Description: "Optional extraction mode: markdown (default) or text"},
						"max_chars":    {Type: "string", Description: "Optional positive integer limit for extracted content length"},
					},
					Required: []string{"url"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "install_skill",
				Description: "Install a skill from a URL. Defaults to the global .agent/skills directory; set target=workspace for the current workspace.",
				Parameters: JSONSchema{
					Type: "object",
					Properties: map[string]JSONSchemaProperty{
						"url":       {Type: "string", Description: "The URL to fetch skill markdown or readable skill instructions from"},
						"name":      {Type: "string", Description: "Optional skill id; derived from the URL when omitted"},
						"overwrite": {Type: "string", Description: "Optional true/false string; defaults to false"},
						"target":    {Type: "string", Description: "Optional install target: global (default) or workspace"},
					},
					Required: []string{"url"},
				},
			},
		},
		{
			Type: "function",
			Function: FunctionDefinition{
				Name:        "mem_save",
				Description: "Save knowledge to memory. Use target=\"longterm\" for durable facts, preferences, and patterns. Use target=\"daily\" for session notes and task context.",
				Parameters: JSONSchema{
					Type: "object",
					Properties: map[string]JSONSchemaProperty{
						"target":  {Type: "string", Description: "Where to save: \"daily\" or \"longterm\""},
						"content": {Type: "string", Description: "The knowledge or note to save"},
					},
					Required: []string{"target", "content"},
				},
			},
		},
	}
}

func cloneDefinitions(definitions []Definition) []Definition {
	cloned := make([]Definition, len(definitions))
	copy(cloned, definitions)
	return cloned
}

func requireString(args map[string]any, key string) (string, error) {
	value, ok := args[key]
	if !ok {
		return "", fmt.Errorf("missing required argument %q", key)
	}

	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("argument %q must be a string", key)
	}
	return text, nil
}

func requireStringAlias(args map[string]any, keys ...string) (string, error) {
	for _, key := range keys {
		value, ok := args[key]
		if !ok {
			continue
		}
		text, ok := value.(string)
		if !ok {
			return "", fmt.Errorf("argument %q must be a string", key)
		}
		return text, nil
	}
	if len(keys) == 0 {
		return "", fmt.Errorf("missing required string argument")
	}
	if len(keys) == 1 {
		return "", fmt.Errorf("missing required argument %q", keys[0])
	}
	return "", fmt.Errorf("missing required argument %q (or %q)", keys[0], keys[1])
}
