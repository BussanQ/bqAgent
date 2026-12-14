package server

import (
	"context"
	"fmt"
	"io"
	"log"

	"bqagent/internal/logging"
	apptrace "bqagent/internal/trace"
)

type turnLog struct {
	sessionFile, traceFile io.Closer
	logWriter, errorWriter io.Writer
	recorder               *apptrace.Recorder
	runID                  string
}

func (inv Invocation) single() bool { return inv == Foreground || inv == Background }
func (inv Invocation) traceMode(mode ChatMode) string {
	if inv == Evaluation {
		return "eval_turn"
	}
	if inv.single() && mode != ChatModeAsk {
		return "agent"
	}
	return string(mode)
}

func (f *TurnFinalizer) openLog() error {
	options := f.options
	f.errorWriter = io.Discard
	f.logWriter = io.Discard
	saved := f.session.Session
	var sessionLog io.Writer = io.Discard
	// The background launcher has already redirected stdout and stderr here.
	if options.Invocation != Background {
		file, err := saved.OpenOutputFile()
		if err != nil {
			return err
		}
		f.sessionFile = file
		sessionLog = logging.NewTimestampWriter(file)
		if options.SessionLogHeader != "" {
			_, _ = io.WriteString(sessionLog, options.SessionLogHeader)
		}
	}
	f.logWriter = turnLogWriter(sessionLog, options.OutputWriter)
	errorsTo := options.ErrorWriter
	if errorsTo == nil {
		errorsTo = options.OutputWriter
	}
	f.errorWriter = turnLogWriter(sessionLog, errorsTo)
	if options.Invocation.single() {
		mode := "foreground"
		if options.Invocation == Background {
			mode = "background"
		}
		fmt.Fprintf(f.errorWriter, "[Session] id=%s mode=%s\n", saved.ID(), mode)
		// CLI errors are printed once at the service boundary, including failures before a lease.
		f.errorWriter = sessionLog
	}
	return nil
}

func (f *TurnFinalizer) startTrace(ctx context.Context, link bool) context.Context {
	if f.service.traceStore == nil {
		return ctx
	}
	c := f.session
	recorder, err := f.service.traceStore.Create(c.Session.ID(), f.turnID, "", f.options.Invocation.traceMode(c.mode), c.model, c.Prompt.Combined())
	if err != nil {
		fmt.Fprintf(f.errorWriter, "trace create failed: %v\n", err)
		return ctx
	}
	f.recorder = recorder
	f.runID = recorder.RunID()
	if file, err := recorder.OpenOutputFile(); err == nil {
		f.traceFile = file
		f.logWriter = io.MultiWriter(f.logWriter, file)
		f.errorWriter = io.MultiWriter(f.errorWriter, file)
	}
	if link {
		if err := c.Session.SetLastRunID(f.runID); err != nil {
			fmt.Fprintf(f.errorWriter, "trace session link failed: %v\n", err)
		}
	}
	return apptrace.WithRunID(ctx, f.runID)
}

func (f *TurnFinalizer) close() {
	if f.traceFile != nil {
		_ = f.traceFile.Close()
	}
	if f.sessionFile != nil {
		_ = f.sessionFile.Close()
	}
	if err := f.session.Session.TrimOutputLog(); err != nil {
		log.Printf("trim session output: %v", err)
	}
}

func turnLogWriter(sessionWriter io.Writer, outputWriter io.Writer) io.Writer {
	if outputWriter != nil {
		return io.MultiWriter(outputWriter, sessionWriter)
	}
	return sessionWriter
}

func writeTurnReply(writer io.Writer, reply string, streamed bool) {
	if writer == nil {
		return
	}
	if streamed {
		_, _ = io.WriteString(writer, "\n")
		return
	}
	_, _ = fmt.Fprintln(writer, reply)
}

func writeTurnError(writer io.Writer, err error) {
	if writer == nil || err == nil {
		return
	}
	_, _ = fmt.Fprintln(writer, err)
}
