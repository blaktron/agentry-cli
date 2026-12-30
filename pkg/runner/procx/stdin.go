package procx

import (
	"io"
	"os"
	"os/exec"
)

// StartFed starts cmd with stdin copied to it while it runs, for a caller that
// then calls Wait. Use it instead of cmd.Stdin wherever stdin can stay open
// after the process has ended (a session's, a connection's): Wait does not
// return before exec.Cmd's own copy of a reader has ended, whatever the
// WaitDelay, so nobody would know of the end until the next bytes came.
//
// This copy is not waited for. It ends with its reader, which is the caller's
// to close, or at the first bytes that come too late. Where the reader is a
// pipe, those bytes and all after them fail for whoever writes them.
func StartFed(cmd *exec.Cmd, stdin io.Reader) error {
	if f, ok := stdin.(*os.File); ok || stdin == nil {
		if f != nil {
			cmd.Stdin = f
		}
		return cmd.Start()
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_, err := io.Copy(in, stdin)
		_ = in.Close()
		if pr, ok := stdin.(*io.PipeReader); ok && err != nil {
			_ = pr.CloseWithError(err)
		}
	}()
	return nil
}
