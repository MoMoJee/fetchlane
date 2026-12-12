package baidu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

const cliInbox = "/apps/bdpan/FetchLane/inbox"

const cliSkillVersion = "v1.7.8"

var (
	cliErrno = regexp.MustCompile(`(?i)"?errno"?\s*[:=]\s*(-?\d+)`)
	cliPwd   = regexp.MustCompile(`(?i)([?&]pwd=)[^&#\s]+`)
	cliToken = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|stoken|sign|key)=)[^&#\s]+`)
)

// CLI uses the official bdpan configuration without reading its credential file.
type CLI struct {
	Path   string
	Config string
}

type cliResponse struct {
	Code       json.RawMessage `json:"code"`
	Errno      json.RawMessage `json:"errno"`
	Error      string          `json:"error"`
	Message    string          `json:"message"`
	HTTPStatus int             `json:"http_status"`
	Data       json.RawMessage `json:"data"`
}

type cliState struct {
	Status     string          `json:"status"`
	TaskID     json.RawMessage `json:"task_id"`
	Errno      json.RawMessage `json:"errno"`
	Message    string          `json:"message"`
	HTTPStatus int             `json:"http_status"`
}

func (c CLI) run(ctx context.Context, timeout time.Duration, sensitive []string, args ...string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	common := []string{"--config-path", c.Config, "--json", "--no-check-update", "--auth-flow", "cli", "--skill-name", "baidu-drive", "--skill-version", cliSkillVersion}
	cmd := exec.CommandContext(ctx, c.Path, append(common, args...)...)
	cmd.WaitDelay = 3 * time.Second
	// Do not forward application secrets or any child output to the service journal.
	for _, key := range []string{"PATH", "HOME", "LANG", "LC_ALL", "SSL_CERT_FILE", "SSL_CERT_DIR", "SYSTEMROOT"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	if cmd.Env == nil {
		cmd.Env = []string{}
	}
	var stderr bytes.Buffer
	cmd.Stderr = &boundedOutput{dst: &stderr, left: 64 << 10}
	var stdout bytes.Buffer
	cmd.Stdout = &boundedOutput{dst: &stdout, left: 4 << 20}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return parseCLI(stdout.Bytes(), stderr.String(), sensitive, err)
}

type boundedOutput struct {
	dst  io.Writer
	left int
}

func (w *boundedOutput) Write(data []byte) (int, error) {
	keep := min(w.left, len(data))
	if _, err := w.dst.Write(data[:keep]); err != nil {
		return 0, err
	}
	w.left -= keep
	return len(data), nil
}

func parseCLI(raw []byte, stderr string, sensitive []string, runErr error) (json.RawMessage, error) {
	var response cliResponse
	var state cliState
	if json.Unmarshal(raw, &response) == nil && len(response.Code) != 0 {
		_ = json.Unmarshal(response.Data, &state)
		if runErr == nil && string(response.Code) == "0" && response.Error == "" && noCLIError(response.Errno) && noCLIError(state.Errno) {
			return response.Data, nil
		}
		message := response.Error
		if message == "" {
			message = state.Message
		}
		if message == "" {
			message = response.Message
		}
		return nil, cliProblem(response.Code, response.Errno, max(response.HTTPStatus, state.HTTPStatus), state, message, sensitive)
	}
	if runErr == nil && json.Valid(raw) {
		return raw, nil
	}
	var exit *exec.ExitError
	if errors.As(runErr, &exit) {
		return nil, cliProblem(json.RawMessage(fmt.Sprint(exit.ExitCode())), nil, 0, state, strings.TrimSpace(stderr), sensitive)
	}
	if runErr != nil {
		return nil, runErr
	}
	return nil, httpapi.NewProblem(502, "baidu_cli_json", "bdpan returned invalid JSON")
}

func noCLIError(code json.RawMessage) bool {
	return len(code) == 0 || string(code) == "null" || string(code) == "0" || string(code) == `"0"`
}

func cliProblem(code, errno json.RawMessage, status int, state cliState, message string, sensitive []string) error {
	if noCLIError(errno) {
		errno = state.Errno
	}
	if noCLIError(errno) {
		if value := cliErrno.FindStringSubmatch(message); len(value) == 2 {
			errno = json.RawMessage(value[1])
		}
	}
	var primary any = code
	if !noCLIError(errno) {
		primary = errno
	} else {
		errno = nil
		if len(code) == 0 && state.Status != "" {
			primary = state.Status
		}
	}
	for _, secret := range sensitive {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, "[redacted]")
		}
	}
	message = cliPwd.ReplaceAllString(message, "${1}[redacted]")
	message = cliToken.ReplaceAllString(message, "${1}[redacted]")
	return &httpapi.Problem{Status: 502, Code: primary, Errno: errno, Source: "baidu", HTTPStatus: status, RawMessage: message}
}
