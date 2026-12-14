package server

import (
	"context"
	"errors"
	"fmt"

	"bqagent/internal/tools"
)

func (service *Service) functionsForTurn(peerKey string, sessionID string) map[string]tools.Function {
	functions := cloneFunctions(service.functions)
	for name, function := range service.subagentFunctions(sessionID) {
		functions[name] = function
	}
	original, ok := functions["bash"]
	keys := stopKeys(peerKey, sessionID)
	if !ok || len(keys) == 0 || service.processGroupStops == nil {
		return functions
	}
	functions["bash"] = func(ctx context.Context, args map[string]any) (string, error) {
		command := commandFromArgs(args)
		if message, blocked := service.environmentCommands.BlockedMessage(keys, command); blocked {
			return message, fmt.Errorf("environment install/repair command blocked after previous failure")
		}
		toolCtx, cancel := context.WithCancel(ctx)
		var timeoutCancel context.CancelFunc
		tracked := false
		if _, ok := classifyEnvironmentCommand(command); ok {
			tracked = true
			toolCtx, timeoutCancel = context.WithTimeout(toolCtx, service.environmentCommands.CommandTimeout())
		}
		unregister := service.processGroupStops.Register(keys, command, cancel)
		cleanup := func() {
			unregister()
			if timeoutCancel != nil {
				timeoutCancel()
			}
			cancel()
		}
		deferred := false
		defer func() {
			if !deferred {
				cleanup()
			}
		}()
		output, err := original(toolCtx, args)
		if result := tools.BashResultFromContext(toolCtx); result != nil && result.Status == tools.BashJobStatusRunning {
			jobs := tools.BashJobsFromContext(toolCtx)
			if done, snapshot := jobs.Completion(result.JobID); done != nil {
				deferred = true
				go func() {
					defer cleanup()
					<-done
					if tracked {
						final := snapshot()
						var jobErr error
						if final.Status != tools.BashJobStatusCompleted {
							jobErr = toolCtx.Err()
							if jobErr == nil {
								jobErr = fmt.Errorf("background command %s: %s", final.Status, final.Error)
							}
						}
						service.environmentCommands.Record(keys, command, final.Output, jobErr)
					}
				}()
			}
		}
		if tracked && !deferred {
			service.environmentCommands.Record(keys, command, output, err)
			if err != nil && errors.Is(err, context.DeadlineExceeded) {
				return output, fmt.Errorf("%s", environmentCommandTimeoutMessage(command, service.environmentCommands.CommandTimeout()))
			}
		}
		return output, err
	}
	return functions
}

func commandFromArgs(args map[string]any) string {
	command, _ := args["command"].(string)
	return command
}
