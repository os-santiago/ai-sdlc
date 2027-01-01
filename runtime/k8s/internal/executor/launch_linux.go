package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/engine"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/enginetelemetry"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/generatortools"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/modelmailbox"
	"github.com/os-santiago/ai-sdlc/runtime/k8s/internal/syntaxgate"
	"golang.org/x/sys/unix"
)

const InputDirectory = "/var/run/ai-sdlc/assignment"
const WorkspaceDirectory = "/workspaces"

// ToolServerName names the generator tools MCP server in SCC's configuration.
const ToolServerName = "ai-sdlc"

// SCCConfiguration is deterministic and contains no provider credential. The
// endpoint is Pod-local; external model calls require a separate authority.
// noBytecode keeps repository commands (for example a Python test run) from
// writing __pycache__ files into the workspace; the candidate delta is the
// workspace, and recipes accept only the intended source changes. SCC hands
// run_shell children an allowlisted environment, so the name is allowlisted
// in its configuration as well.
const noBytecodeName, noBytecodeValue = "PYTHONDONTWRITEBYTECODE", "1"

func SCCConfiguration(p Profile, toolchain *Toolchain) []byte {
	return SCCToolConfiguration(p, toolchain, nil)
}

// ToolsEnabled reports whether a generation offers tools: the profile enables
// them and the assignment's manifest declares some.
func ToolsEnabled(p Profile, tools *generatortools.Spec) bool {
	return p.Version == ProfileVersion && p.Tools != nil && tools != nil
}

// ShellOmitted reports a generation whose build and test run only through the
// manifest's CI tools: tools are enabled and the repository has no generation
// toolchain. Its tool surface (ToolSurface) has no run_shell, and SCC denies
// every command. With a toolchain the reviewed local test command stays the
// generator's check, and it runs with run_shell (toolchainGuidance).
func ShellOmitted(p Profile, toolchain *Toolchain, tools *generatortools.Spec) bool {
	return ToolsEnabled(p, tools) && toolchain == nil
}

// ToolSurface is the tool surface the mailbox restricts a generation's model
// requests to (modelmailbox.RestrictTools): with generator tools, only the
// file tools and the CI tools, plus run_shell with a toolchain; without tools
// none ("", every tool SCC registers, as before).
func ToolSurface(p Profile, toolchain *Toolchain, tools *generatortools.Spec) string {
	switch {
	case !ToolsEnabled(p, tools):
		return ""
	case toolchain != nil:
		return modelmailbox.SurfaceCIShell
	default:
		return modelmailbox.SurfaceCI
	}
}

// ShellTool is SCC's shell tool, which a ShellOmitted generation is not offered.
const ShellTool = modelmailbox.ShellToolName

// gitDenyPaths keep SCC's file tools from reading or writing Git metadata
// anywhere in the workspace (a planted .git file or directory could redirect
// Git to an attacker's configuration). They are globs, so SCC does not turn
// them into sandbox mount masks.
var gitDenyPaths = []string{"**/.git", "**/.git/**"}

// SCCToolConfiguration is SCCConfiguration with the manifest's generator
// tools, offered only when ToolsEnabled. SCC runs unattended (-y), so its
// autoApprove list does not limit what runs and it registers every tool
// whatever this configuration says: the mailbox decides the tools the model is
// offered (ToolSurface), and autoApprove lists the same tools only for
// clarity. A ShellOmitted generation also denies every command it is given.
// Every generation denies the file tools Git metadata (gitDenyPaths).
func SCCToolConfiguration(p Profile, toolchain *Toolchain, toolSpec *generatortools.Spec) []byte {
	return sccRunConfiguration(p, toolchain, toolSpec, "")
}

// sccRunConfiguration is SCCToolConfiguration as SCC reads it for one run:
// with a non-empty baseline, the tools server's entry also sets
// generatortools.BaselineCommitEnv to the baseline commit the launcher
// resolved before SCC started (issue #894). SCC spawns MCP servers with its
// scrubbed base environment plus only the entry's env (sc-agent-cli
// src/mcp/client.ts at the pinned revision), so a variable set in SCC's own
// environment never reaches the server; run_shell children never see the
// entry's env.
func sccRunConfiguration(p Profile, toolchain *Toolchain, toolSpec *generatortools.Spec, baseline string) []byte {
	tools := []string{"read_file", "list_dir", "search_text", "memory_read", "write_file", "edit_file", ShellTool, "git", "memory_write", "code_query", "repo_probe"}
	if p.Version == ReviewProfileVersion {
		tools = []string{"read_file", "list_dir", "search_text", "code_query"}
	}
	if surface := ToolSurface(p, toolchain, toolSpec); surface != "" {
		tools = slices.DeleteFunc(tools, func(name string) bool { return !modelmailbox.SurfaceAllows(surface, name) })
	}
	omitShell := ShellOmitted(p, toolchain, toolSpec)
	model := map[string]any{"provider": "openai-compatible", "baseUrl": "http://127.0.0.1:8091/v1", "apiKey": "offline-mailbox-placeholder", "model": p.Model, "temperature": 0.2, "maxTokens": p.MaxTokens, "stream": false}
	if p.CallSeconds != 0 {
		// SCC waits past the mailbox window so the bounded broker decides.
		model["timeout"] = sccWaitMillis(p)
	}
	enabled := ToolsEnabled(p, toolSpec)
	if enabled {
		// SCC loads MCP servers only from this trusted configuration; tools
		// surface as mcp__<server>__<tool> and need the same auto-approval.
		for _, tool := range toolSpec.Tools {
			tools = append(tools, "mcp__"+ToolServerName+"__"+tool.Name)
		}
	}
	config := map[string]any{
		"model":       model,
		"permissions": map[string]any{"autoApprove": tools, "denyPaths": []string{".env", ".env.*", "**/*.key", "**/*.pem", "**/id_rsa*", "**/.ssh/*", "**/credentials*"}},
	}
	if p.Version == ProfileVersion {
		permissions := config["permissions"].(map[string]any)
		permissions["denyPaths"] = append(permissions["denyPaths"].([]string), gitDenyPaths...)
	}
	if enabled {
		spec, _ := json.Marshal(toolSpec)
		// The server exits once SCC writes its summary (generatortools.WatchDone):
		// SCC itself never stops it, and would not exit while it runs.
		server := map[string]any{
			"command":   "/executor",
			"args":      []string{"tools-mcp", "--spec", string(spec), "--wait-seconds", fmt.Sprint(p.Tools.Seconds), "--done-file", SummaryFile(WorkspaceDirectory)},
			"timeoutMs": (p.Tools.Seconds + 30) * 1000,
		}
		if baseline != "" {
			server["env"] = map[string]string{generatortools.BaselineCommitEnv: baseline}
		}
		config["mcp"] = map[string]any{"servers": map[string]any{ToolServerName: server}}
	}
	if p.Version != ReviewProfileVersion {
		// Toolchain variables reach run_shell children the same way; PATH,
		// TMPDIR and XDG_CACHE_HOME are already in SCC's base allowlist.
		config["run_shell"] = map[string]any{"allowedEnvVars": append([]string{noBytecodeName}, toolchain.envNames()...)}
	}
	if omitShell {
		config["permissions"].(map[string]any)["denyCommands"] = []string{"*"}
	}
	if p.Version == ReviewProfileVersion {
		config["roles"] = map[string]string{"reviewer": p.Model}
		permissions := config["permissions"].(map[string]any)
		permissions["denyCommands"] = []string{"*"}
		permissions["denyGitMutation"] = true
		permissions["profile"] = "traditional"
	}
	raw, _ := json.Marshal(config)
	return raw
}

// sccWaitMillis outlasts the mailbox window, so SCC never abandons (and
// retries) a call that the broker is still allowed to complete.
func sccWaitMillis(p Profile) int64 {
	return (p.CallWindow() + 15*time.Second).Milliseconds()
}

// ProjectedProcessSeconds reads the projected assignment and profile, bound to
// assignmentDigest, and returns their ProcessSeconds. Any invalid input keeps
// DefaultProcessSeconds; Run then rejects the same input.
func ProjectedProcessSeconds(inputDirectory, assignmentDigest string, now time.Time) int {
	raw, err := readProjected(inputDirectory+"/assignment.json", MaxWireAssignmentBytes)
	if err != nil {
		return DefaultProcessSeconds
	}
	a, err := ParseAssignment(raw, assignmentDigest, now)
	if err != nil {
		return DefaultProcessSeconds
	}
	profileRaw, err := readProjected(inputDirectory+"/profile.json", MaxProfileBytes)
	if err != nil {
		return DefaultProcessSeconds
	}
	p, err := parseWorkloadProfile(profileRaw, a.ProfileSHA256)
	if err != nil {
		return DefaultProcessSeconds
	}
	return ProcessSeconds(p)
}

// readProjected reads only a fixed file from a trusted read-only projection.
// Kubernetes ConfigMap projections use symlinks, so no-follow is inappropriate
// here. Repository files must never be passed to this function.
func readProjected(path string, limit int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, ErrInvalid
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > int64(limit) {
		return nil, ErrInvalid
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(limit+1)))
	if err != nil || len(b) > limit {
		return nil, ErrInvalid
	}
	return b, nil
}

// Run is the fixed PID-1 workload entry point. Its return code reports only SCC
// process completion, never acceptance, review, release or deployment success.
// The caller exits immediately; external observation of container termination
// is required before collecting a candidate, including on exit zero.
func Run(ctx context.Context, assignmentDigest string) int {
	raw, err := readProjected(InputDirectory+"/assignment.json", MaxWireAssignmentBytes)
	if err != nil {
		return 1
	}
	a, err := ParseAssignment(raw, assignmentDigest, time.Now())
	if err != nil {
		return 1
	}
	ctx, cancel := context.WithDeadline(ctx, time.UnixMilli(a.ExpiresAt))
	defer cancel()
	profileRaw, err := readProjected(InputDirectory+"/profile.json", MaxProfileBytes)
	if err != nil {
		return 1
	}
	p, err := launchProfile(a, profileRaw)
	if err != nil {
		return 1
	}
	policy, err := engine.ReadRequiredADevBundle(InputDirectory+"/adev-profile.yaml", p.ADevSHA256)
	if err != nil {
		return 1
	}
	config, err := readProjected(InputDirectory+"/scc-config.json", MaxProfileBytes)
	if err != nil || string(config) != string(SCCToolConfiguration(p, a.Toolchain, a.Tools)) {
		return 1
	}
	uid, err := readProjected("/var/run/ai-sdlc/pod/uid", 128)
	if err != nil {
		return 1
	}
	start := Start{"ai-sdlc.executor-start/v1", strings.TrimSpace(string(uid)), assignmentDigest, a.TreeSHA256}
	waitCtx, stopWait := context.WithTimeout(ctx, StartWait)
	err = WaitStart(waitCtx, WorkspaceDirectory, start)
	stopWait()
	if err != nil {
		return 1
	}
	if _, err = ParseAssignment(raw, assignmentDigest, time.Now()); err != nil {
		return 1
	}
	if VerifySource(WorkspaceDirectory, a) != nil {
		return 1
	}
	stateDirectory := WorkspaceDirectory
	if p.Version == ReviewProfileVersion {
		stateDirectory = "/review-state"
	}
	for _, name := range []string{"home", "tmp", "run"} {
		if os.Mkdir(filepath.Join(stateDirectory, name), 0700) != nil {
			return 1
		}
	}
	// The baseline commit is resolved here, before SCC starts, and passed to
	// every trusted git call: the generation's Git directory and its refs are
	// generator-writable once the generation has a shell (issue #894).
	baseline := ""
	baselineCtx, stopBaseline := context.WithTimeout(ctx, BaselineBound)
	if p.Version != ReviewProfileVersion {
		baseline, err = InitializeBaseline(baselineCtx, WorkspaceDirectory, "/opt/ai-sdlc/empty-git-template")
	}
	stopBaseline()
	if err != nil {
		return 1
	}
	p, ok := generationProfile(a, p, time.Now())
	if !ok {
		return 1
	}
	// After the repair cut: the tool guidance counts the runs that fit p.
	prompt := stateDirectory + "/run/prompt.md"
	if os.WriteFile(prompt, []byte(launchPrompt(a, policy, p)), 0600) != nil {
		return 1
	}
	// SCC reads the configuration verified above from a sealed anonymous
	// file it inherits on a fixed descriptor (issue #1330): the projected
	// ConfigMap file is world-readable, and any writable-directory copy a
	// same-UID process could swap between verification and read. The
	// descriptor is prepared now and re-sealed before every run
	// (runGeneration), so a continuation never reads a changed copy. The
	// copy is the verified configuration plus the resolved baseline commit
	// for the tools server (sccRunConfiguration).
	sccConfig := &configCopy{want: sccRunConfiguration(p, a.Toolchain, a.Tools, baseline)}
	if sccConfig.refresh() != nil {
		return 1
	}
	if a.Toolchain != nil && prepareToolchain(ToolchainDirectory, ScratchDirectory, a.Toolchain) != nil {
		return 1
	}
	env := launchEnvironment(p, a.Toolchain, stateDirectory)
	runCtx, stopRun := context.WithTimeout(ctx, time.Duration(p.MaxSeconds)*time.Second)
	defer stopRun()
	args := sccArguments(p, prompt, stateDirectory)
	if p.Version == ReviewProfileVersion {
		env = append(env, "SC_ROLE_MAX_FIXES=0")
	}
	started := time.Now()
	tail := &stderrTail{}
	stop := ends{stop: Stop{StopVersion, start.PodUID, assignmentDigest}, config: sccConfig}
	if p.Version == ProfileVersion {
		stop.telemetry = &telemetryRuns{}
	}
	if calls := CallLimit(a); calls > 0 {
		stop.calls = CallBudget{CallBudgetVersion, start.PodUID, calls}
	}
	end := runGeneration(runCtx, p, stop, env, args, tail)
	// The scope check (issue #1296): a clean exit whose candidate is
	// outside the publication scope continues once while the generation's
	// budgets allow. It runs before the build check, so the change it
	// reverts or consolidates is built before handoff; the build check
	// counts its steps and run (priorSteps, priorRuns).
	priorSteps, priorRuns := 0, 0
	if end.err == nil && !end.byCallBudget && scopeCheckApplies(a, p) {
		end, priorSteps, priorRuns = scopeChecked(ctx, runCtx, a, p, stop, env, prompt, started, tail, end, baseline)
	}
	// The build check (issue #1097): a clean exit with an unbuilt final edit
	// continues while the generation's budgets allow, and is labeled
	// otherwise. Every other exit of the first run is returned as before.
	if end.err == nil && !end.byCallBudget && p.Version == ProfileVersion && ToolsEnabled(p, a.Tools) {
		end = buildChecked(ctx, runCtx, a, p, stop, env, prompt, started, tail, end, priorSteps, priorRuns, baseline)
	}
	// The syntax gate (issue #1831): a clean exit whose candidate holds a
	// changed file that does not parse continues, at most MaxSyntaxNudges
	// times, while the generation's budgets allow. It runs after the build
	// check, on the generation's final edit; the final gate below decides.
	if end.err == nil && !end.byCallBudget && !end.salvage && p.Version == ProfileVersion {
		end = syntaxChecked(ctx, runCtx, a, p, stop, env, prompt, started, tail, end, baseline)
	}
	label, err := end.label, end.err
	// SCC's original termination, for the operator log only (issue #1030):
	// the exit codes below collapse most of it to 1 or 124. Written on every
	// end, so a record SCC or its tools wrote is overwritten; a successful
	// run keeps no stderr. Best effort: a failed write changes nothing.
	termination := SCCTermination{Label: label, RunEnded: runCtx.Err() != nil}
	if err != nil {
		termination.Tail = tail.Text()
	}
	writeSCCTermination(termination)
	// SCC measures its time budget on the wall clock; the monotonic reading
	// stops during a host suspend, and the wall clock can be stepped. Both
	// are kept and the classification uses the larger.
	// A run whose configuration copy could not be rewritten never ran; the
	// generation fails closed, never salvaged or exported.
	if sccConfig.refused {
		return 1
	}
	monotonic, wall := time.Since(started), time.Now().Round(0).Sub(started.Round(0))
	code := launcherExit(a, p, end, runCtx.Err() != nil, monotonic, wall)
	// The export holds only what build_test, the build check and the
	// syntax gate see (issues #1099 and #1831): ignored files the baseline
	// lacks are removed before an exported exit, with or without generator
	// tools, so the syntax gate's listing (which follows the ignore rules)
	// is exactly the export.
	if p.Version == ProfileVersion {
		code = alignExport(ctx, WorkspaceDirectory, code, baseline)
	}
	// The final syntax gate (issue #1831), on the export as aligned: an
	// exported exit whose candidate still holds an unparseable changed file
	// exits SyntaxInvalidExitCode, or the budget's own syntax-refused code
	// when a launcher budget ended the generation (issue #1865), which the
	// controller never exports, so it never reaches verification. The
	// termination message names the first such file and line for the
	// operator.
	if p.Version == ProfileVersion {
		var finding *syntaxgate.Finding
		if code, finding = syntaxGateExit(ctx, WorkspaceDirectory, code, baseline); finding != nil {
			if ValidSyntaxLocation(finding.Path, finding.Line) {
				termination.SyntaxPath, termination.SyntaxLine = finding.Path, finding.Line
			}
			writeSCCTermination(termination)
		}
	}
	// Every run's engine self-report (issue #1670), for the controller to
	// read after the worker terminated (workspace-transfer engine-telemetry).
	// Collected only now, after the exit code was decided on the launcher's
	// own clocks: the self-report's collection never delays a decision or
	// enters a measurement. Best effort.
	if stop.telemetry != nil {
		_ = enginetelemetry.WriteRecord(stateDirectory, stop.telemetry.record())
	}
	return code
}

// launcherExit maps how the generation ended to the launcher's exit code.
// runEnded reports that the run's own time ran out; monotonic and wall are
// the generation's elapsed time on both clocks.
func launcherExit(a Assignment, p Profile, end sccRun, runEnded bool, monotonic, wall time.Duration) int {
	err, byStop := end.err, end.byStop
	spent := end.byCallBudget && !byStop
	if err == nil && !spent {
		if p.Version == ReviewProfileVersion && VerifySource(WorkspaceDirectory, a) != nil {
			return 1
		}
		if end.unbuilt {
			return UnbuiltFinalEditExitCode
		}
		return 0
	}
	// SCC killed on the controller's stop, before its own time ran out: the
	// generation ended on a failed model call, not on an error of its own.
	if stoppedOnRequest(byStop, err, runEnded) {
		return ModelFailureExitCode
	}
	// The mailbox refused a call beyond the generation's call allocation
	// (CallBudget, #957): it ended between steps, like SCC's budget exit
	// 22, and is exported and classified the same way (the step budget, or
	// the time budget at or after its deadline). A controller's stop above
	// takes precedence.
	if spent {
		return budgetExitCode(p, monotonic, wall)
	}
	// A continuation that failed on its own, or that the run's own time
	// cut, exports the earlier run's finished change, restored from its
	// snapshot, as unbuilt (continuationExit).
	if end.salvage {
		return UnbuiltFinalEditExitCode
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if p.Version == ReviewProfileVersion && exit.ExitCode() == 10 && VerifySource(WorkspaceDirectory, a) != nil {
			return 1
		}
		switch exit.ExitCode() {
		case 22:
			return budgetExitCode(p, monotonic, wall)
		case 10, 20, 21, 23:
			// SCC's own codes, passed through unchanged. 23 (livelock,
			// candidate.LivelockExitCode) is exported like the launcher's
			// budget codes 25 and 26, which no SCC code shares.
			return exit.ExitCode()
		}
	}
	if runEnded {
		return 124
	}
	return 1
}

// sccRun is how one SCC run, or a generation with its continuations, ended.
type sccRun struct {
	label  string
	byStop bool
	// byCallBudget: the mailbox ended the run at its call allocation
	// (CallBudget).
	byCallBudget bool
	err          error
	// unbuilt: the generation ended cleanly with an unbuilt final edit.
	unbuilt bool
	// salvage: a continuation failed on its own (continuationExit).
	salvage bool
}

// ends are the markers that end a running generation from outside SCC: the
// controller's stop after a failed model call (#1054) and, for a generation
// with a call limit (CallLimit), the mailbox's call budget marker (#957).
type ends struct {
	stop  Stop
	calls CallBudget
	// config is SCC's verified configuration, sealed and re-sealed before
	// every run (issue #1330). It travels with the markers because every
	// run of the generation, continuations included, receives them.
	config *configCopy
	// telemetry collects every run's engine self-report (issue #1670) when
	// it is not nil: generations only. Evaluation data, never a decision.
	telemetry *telemetryRuns
}

// telemetryRuns are a generation's engine self-reports in run order. Each
// run's collection ends in the background (its grace after SCC exited), so
// the launcher never waits on one before deciding how the generation ended;
// record waits for them all.
type telemetryRuns struct {
	pending []chan enginetelemetry.Run
}

func (t *telemetryRuns) add(run enginetelemetry.Run) {
	c := make(chan enginetelemetry.Run, 1)
	c <- run
	t.pending = append(t.pending, c)
}

func (t *telemetryRuns) later() chan<- enginetelemetry.Run {
	c := make(chan enginetelemetry.Run, 1)
	t.pending = append(t.pending, c)
	return c
}

// record waits for every run's collection, each bounded by its grace, and
// returns them in run order.
func (t *telemetryRuns) record() enginetelemetry.Record {
	r := enginetelemetry.Record{Version: enginetelemetry.RecordVersion}
	for _, c := range t.pending {
		r.Add(<-c)
	}
	return r
}

// runGeneration runs SCC once with args. A generation can be stopped by the
// controller after a failed model call (#1054), or ended by the mailbox at
// its call allocation (#957): each watch kills SCC's process group.
func runGeneration(runCtx context.Context, p Profile, stop ends, env, args []string, tail *stderrTail) sccRun {
	// A run starts only after the verified bytes are sealed into a fresh
	// anonymous file, whose descriptor the child inherits: there is no
	// configuration path a same-UID process could swap or rewrite.
	if err := stop.config.refresh(); err != nil {
		return sccRun{label: "config", err: err}
	}
	sccCtx, stopSCC := context.WithCancel(runCtx)
	defer stopSCC()
	stopped := watchStop(sccCtx, p, stop.stop, stopSCC)
	spent := watchCallBudget(sccCtx, p, stop.calls, stopSCC)
	label, err := runTelemetered(sccCtx, "/usr/local/bin/scc", WorkspaceDirectory+"/repository", env, args, stop.config.file, tail, stop.telemetry)
	byStop, byCallBudget := collectEnds(p, stop, stopped, spent)
	return sccRun{label: label, byStop: byStop, byCallBudget: byCallBudget, err: err}
}

// TelemetryDescriptor is SCC's descriptor for the run summary v2 (issue
// #1670): ExtraFiles' second entry, after the configuration on descriptor 3
// (sccConfigEnvPath), which SCC refuses to share with telemetry.
const TelemetryDescriptor = 4

// runTelemetered runs SCC like runObserved with config as descriptor 3. When
// record is not nil it also hands SCC the write end of a fresh pipe as
// TelemetryDescriptor, named by --telemetry-fd, reads the pipe while SCC
// runs and for at most enginetelemetry.DefaultGrace after it exits, and adds
// the run's self-report, judged against the launcher's own observation of
// the process (enginetelemetry.Evaluate), to record. The pipe's read end
// never reaches SCC (os.Pipe descriptors are close-on-exec and only the
// write end, which is write-only, is in ExtraFiles), and the launcher closes
// its copy of the write end once SCC started, so SCC's exit ends every write
// end the launcher granted. Nothing about the run's outcome depends on the
// self-report: a pipe that cannot be created runs SCC without it.
func runTelemetered(ctx context.Context, binary, dir string, env, args []string, config *os.File, tail io.Writer, runs *telemetryRuns) (string, error) {
	if runs == nil {
		return runObserved(ctx, binary, dir, env, args, []*os.File{config}, tail)
	}
	r, w, err := os.Pipe()
	if err != nil {
		end, err := runObservedEnd(ctx, binary, dir, env, args, []*os.File{config}, tail, nil)
		runs.add(enginetelemetry.Evaluate(enginetelemetry.Read{Failed: true}, observation(end, 0)))
		return end.label, err
	}
	collector := enginetelemetry.Collect(r)
	args = append(slices.Clone(args), "--telemetry-fd", strconv.Itoa(TelemetryDescriptor))
	begun := time.Now()
	end, runErr := runObservedEnd(ctx, binary, dir, env, args, []*os.File{config, w}, tail, func() { _ = w.Close() })
	elapsed := max(time.Since(begun), time.Now().Round(0).Sub(begun.Round(0)))
	_ = w.Close() // SCC never started: close it here instead.
	// The collection's grace runs in the background: SCC's end returns now.
	result := runs.later()
	go func() {
		result <- enginetelemetry.Evaluate(collector.Finish(enginetelemetry.DefaultGrace), observation(end, elapsed))
	}()
	return end.label, runErr
}

// observation is the launcher's own observation of an SCC process for the
// self-report's cross-check.
func observation(end processEnd, elapsed time.Duration) enginetelemetry.Observation {
	code, exited := end.exited()
	return enginetelemetry.Observation{Started: end.started, Exited: exited, ExitCode: code, Elapsed: elapsed}
}

// collectEnds ends both watches once SCC has ended and reports which markers
// ended the run. The controller's stop always wins: when the call budget
// watch killed SCC, the stop marker may already be present while its own
// watch, cancelled by that kill, never read it, so the exact stop marker is
// checked again before the run is classified as a call budget end.
func collectEnds(p Profile, stop ends, stopped, spent func() bool) (byStop, byCallBudget bool) {
	byStop, byCallBudget = stopped(), spent()
	if byCallBudget && !byStop && p.Version == ProfileVersion {
		byStop = stopPresent(stopDirectory, stop.stop)
	}
	return byStop, byCallBudget
}

// buildChecked runs the build check after a clean SCC exit (build_check.go):
// while the final candidate holds an unbuilt final edit and buildNudge
// allows, SCC runs again with the original prompt and BuildCheckNote, its
// summary of the earlier run moved aside so the tools server of the new run
// waits for the new summary. The finished candidate is kept as a snapshot
// first (snapshotWorkspace); a continuation that fails on its own, or that
// the run's own time cuts (runCtx), gets that candidate restored, within the
// launcher's own bound (ctx), and is salvaged. It returns the last run's end,
// unbuilt when the generation still ends cleanly with such an edit.
// priorSteps and priorRuns are the steps and runs of a scope check
// continuation before it (scopeChecked), 0 when none ran: the build check's
// continuations stay within the steps the first run was given.
func buildChecked(ctx, runCtx context.Context, a Assignment, p Profile, stop ends, env []string, prompt string, started time.Time, tail *stderrTail, end sccRun, priorSteps, priorRuns int, baseline string) sccRun {
	run := func(args []string) sccRun { return runGeneration(runCtx, p, stop, env, args, tail) }
	return buildCheck(ctx, runCtx, WorkspaceDirectory, a, p, prompt, started, end, priorSteps, priorRuns, run, baseline)
}

// buildCheck is buildChecked on the workspace under parent, with each
// continuation started by run. baseline is the baseline commit's object id,
// resolved before the generation ran.
func buildCheck(ctx, runCtx context.Context, parent string, a Assignment, p Profile, prompt string, started time.Time, end sccRun, priorSteps, priorRuns int, run func(args []string) sccRun, baseline string) sccRun {
	diff := generatortools.GitCandidate("/usr/bin/git", parent+"/git", parent+"/repository", parent+"/tmp", baseline)
	summary := SummaryFile(parent)
	usedSteps, readable := priorSteps, true
	for n := 0; ; n++ {
		steps, ok := summarySteps(summary)
		usedSteps, readable = usedSteps+steps, readable && ok
		records, _ := generatortools.ReadBuildRecords(generatortools.BuildRecordFile(parent))
		current, diffErr := diff(runCtx)
		if errors.Is(diffErr, generatortools.ErrGitAttributes) {
			// The generation planted Git attributes the check cannot
			// trust: it cannot tell, and labels rather than continues.
			end.unbuilt = true
			return end
		}
		modules, err := unbuiltModules(*a.Tools, current, diffErr, records)
		if err != nil || len(modules) == 0 {
			return end
		}
		plan, fits := buildNudge(p, n, priorRuns+n+1, usedSteps, len(records), time.Since(started))
		if !readable || !fits {
			end.unbuilt = true
			return end
		}
		original, err := os.ReadFile(prompt)
		continued := fmt.Sprintf("%s/run/prompt-build-check-%d.md", parent, n+1)
		if err != nil || os.WriteFile(continued, append(original, BuildCheckNote(modules)...), 0600) != nil {
			end.unbuilt = true
			return end
		}
		finished, err := snapshotWorkspace(runCtx, parent, baseline)
		// The snapshot takes time of its own: the continuation's budget is
		// measured again after it.
		plan, fits = buildNudge(p, n, priorRuns+n+1, usedSteps, len(records), time.Since(started))
		if err != nil || !fits || os.Rename(summary, fmt.Sprintf("%s/run/summary-%d.json", parent, n)) != nil {
			end.unbuilt = true
			return end
		}
		end = run(continuationArgumentsAt(p, parent, continued, plan))
		if end.byCallBudget && !end.byStop {
			// The continuation spent the generation's call allocation:
			// it ended between steps, like SCC's budget exit 22, and the
			// workspace holds what its completed steps wrote.
			return end
		}
		if end.err != nil {
			code := -1
			var exit *exec.ExitError
			if errors.As(end.err, &exit) {
				code = exit.ExitCode()
			}
			clean, salvage := continuationExit(code)
			if !clean {
				end.salvage = salvage && !end.byStop
				if end.salvage {
					// Best effort: a restore that fails exports the
					// workspace as it is, which verification decides.
					_ = restoreWorkspace(ctx, parent, finished)
				}
				return end
			}
			end.err = nil
		}
	}
}

// continuationArguments are sccArguments for a continuation: its prompt and
// the step and time budget buildNudge allowed.
func continuationArguments(p Profile, prompt string, plan nudgePlan) []string {
	return continuationArgumentsAt(p, WorkspaceDirectory, prompt, plan)
}

// continuationArgumentsAt is continuationArguments for the generation whose
// state directory is stateDirectory.
func continuationArgumentsAt(p Profile, stateDirectory, prompt string, plan nudgePlan) []string {
	args := sccArguments(p, prompt, stateDirectory)
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--max-seconds":
			args[i+1] = strconv.Itoa(plan.Seconds)
		case "--max-steps":
			args[i+1] = strconv.Itoa(plan.Steps)
		}
	}
	return args
}

// stoppedOnRequest reports a run that ended because the launcher killed SCC on
// the controller's stop (byStop, from watchStop): runObserved reports the kill
// as ErrProcess, and the run's own time had not run out (runEnded), which
// keeps its 124. Once the watcher has cancelled the run, a racing SCC exit is
// masked by the cancelled context (runObserved returns ErrProcess) and is
// reported as 27, not its own code.
func stoppedOnRequest(byStop bool, err error, runEnded bool) bool {
	return byStop && errors.Is(err, ErrProcess) && !runEnded
}

// stopDirectory is where watchStop looks for the marker; a variable only for
// tests.
var stopDirectory = WorkspaceDirectory

// watchStop watches for the controller's stop marker (WatchStop) while a
// generation's SCC runs, and calls kill when it appears. The returned function
// ends the watch and reports whether the marker was seen before SCC ended; it
// must be called once SCC has ended. Reviews are never stopped this way.
func watchStop(ctx context.Context, p Profile, expected Stop, kill context.CancelFunc) func() bool {
	if p.Version != ProfileVersion {
		return func() bool { return false }
	}
	ctx, cancel := context.WithCancel(ctx)
	seen := make(chan bool, 1)
	go func() {
		found := WatchStop(ctx, stopDirectory, expected) == nil
		if found {
			kill()
		}
		seen <- found
	}()
	return func() bool {
		cancel()
		return <-seen
	}
}

// terminationMessagePath is TerminationMessagePath; a variable only for tests.
var terminationMessagePath = TerminationMessagePath

// writeSCCTermination writes SCC's termination record to the container's
// termination message file, which the kubelet creates. It never creates the
// file elsewhere and ignores any failure: the record is a diagnostic only.
func writeSCCTermination(t SCCTermination) {
	record := FormatSCCTermination(t)
	if record == nil {
		return
	}
	f, err := os.OpenFile(terminationMessagePath, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return
	}
	_, _ = f.Write(record)
	_ = f.Close()
}

// generationProfile is the profile Run starts SCC with at now. A repair or
// external review child must be authorized for its profile, and its
// generation is cut by RepairGenerationSeconds: it ends CaptureSeconds before
// the command expires, so a child whose expiry was cut still has time to
// export. Every generation keeps the profile's step budget: a repair
// child's signed RemainingCalls and a first attempt's ModelCalls (a work item
// budget that keeps a repair reserve) are enforced by the mailbox instead
// (CallLimit, #957), which ends the generation on its step budget, exported,
// before the controller's ledger would refuse a call. Any other generation
// keeps its profile.
func generationProfile(a Assignment, p Profile, now time.Time) (Profile, bool) {
	if a.Repair == nil && a.ExternalReview == nil {
		return p, true
	}
	if p.Version != ProfileVersion || (a.Repair != nil && !RepairAllowed(a, p)) {
		return Profile{}, false
	}
	seconds, ok := RepairGenerationSeconds(p.MaxSeconds, a.ExpiresAt, now)
	if !ok {
		return Profile{}, false
	}
	p.MaxSeconds = seconds
	return p, true
}

// sccConfigEnvPath names, inside SCC, the descriptor carrying the verified
// configuration: the child's descriptor 3 is ExtraFiles' first entry. The
// file is an anonymous, sealed memfd — it never had a filesystem path, so
// SC_CONFIG_PATH is a /proc/self/fd link. SCC's loader opens and stats it
// like any path (the link resolves to a deleted name outside the workspace,
// which keeps the configuration at global scope) (issue #1330).
const sccConfigEnvPath = "/proc/self/fd/3"

// configCopy is SCC's verified configuration: the bytes it must hold, an
// open descriptor of a sealed anonymous file holding exactly them, and
// whether preparing that file failed.
type configCopy struct {
	want    []byte
	file    *os.File
	refused bool
}

var errConfigCopy = errors.New("SCC configuration descriptor unavailable")

// sealedConfig returns an open descriptor of an anonymous file (memfd)
// holding config, mode 0400, sealed against every change: F_SEAL_WRITE,
// F_SEAL_SHRINK and F_SEAL_GROW fix its contents and size, F_SEAL_SEAL fixes
// the seals. Unlike an unlinked regular file — whose inode a same-UID
// process can still chmod and rewrite through /proc/<pid>/fd — a sealed
// memfd's contents and size cannot be altered by any process, whatever
// descriptor or link it finds. Seals do not cover metadata: a same-UID
// process could still chmod the inode, which can deny a run but never
// substitute the configuration (issue #1330). memfd sealing is a new
// runtime dependency (kernel 3.17+; supported by gVisor); when it is
// absent the refresh fails closed and no run starts.
func sealedConfig(config []byte) (*os.File, error) {
	fd, err := unix.MemfdCreate("scc-config", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "scc-config")
	if _, err = f.Write(config); err != nil {
		f.Close()
		return nil, err
	}
	if err = f.Chmod(0400); err != nil {
		f.Close()
		return nil, err
	}
	seals := unix.F_SEAL_SEAL | unix.F_SEAL_SHRINK | unix.F_SEAL_GROW | unix.F_SEAL_WRITE
	if _, err = unix.FcntlInt(f.Fd(), unix.F_ADD_SEALS, seals); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// refresh replaces the copy with a freshly sealed file holding the verified
// bytes. Any failure, or a missing copy description, marks the copy refused
// and fails closed.
func (c *configCopy) refresh() error {
	if c == nil {
		return errConfigCopy
	}
	if len(c.want) == 0 {
		c.refused = true
		return errConfigCopy
	}
	f, err := sealedConfig(c.want)
	if err != nil {
		c.refused = true
		return errConfigCopy
	}
	if c.file != nil {
		_ = c.file.Close()
	}
	c.file = f
	return nil
}

// launchEnvironment is SCC's complete, explicit environment. With a
// toolchain, its declared directories precede the worker image's on PATH,
// TMPDIR and the XDG cache move to the disk-backed scratch volume, and the
// reviewed toolchain variables follow in a fixed order.
func launchEnvironment(p Profile, toolchain *Toolchain, stateDirectory string) []string {
	temporary := stateDirectory + "/tmp"
	if toolchain != nil {
		temporary = ScratchDirectory + "/tmp"
	}
	env := []string{
		"PATH=" + toolchain.SearchPath(), "HOME=" + stateDirectory + "/home", "TMPDIR=" + temporary, "LC_ALL=C.UTF-8", "NO_COLOR=1", "CI=1",
		"SC_CONFIG_PATH=" + sccConfigEnvPath, "SC_BASE_URL=http://127.0.0.1:8091/v1", "SC_MODEL=" + p.Model,
		"NODE_OPTIONS=--max-old-space-size=256", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		noBytecodeName + "=" + noBytecodeValue,
	}
	if p.Version == ProfileVersion {
		env = append(env, GitEnvironment(WorkspaceDirectory)...)
	}
	if p.CallSeconds != 0 {
		// The mailbox sends headers only with the completed answer.
		env = append(env, "SC_PROVIDER_CONNECT_TIMEOUT_MS="+strconv.FormatInt(sccWaitMillis(p), 10))
	}
	if toolchain != nil {
		env = append(env, "XDG_CACHE_HOME="+ScratchDirectory+"/cache")
		for _, name := range toolchain.envNames() {
			env = append(env, name+"="+toolchain.Env[name])
		}
	}
	return env
}

// GitEnvironment pins Git for a generation whose workspace is workspace (the
// repository and the separate Git directory InitializeBaseline created). SCC
// runs git (its git tool, and its own status and diff checks) with its full
// environment. GIT_DIR and GIT_WORK_TREE make Git ignore any .git file or
// directory the generator plants in the repository, which could otherwise
// redirect it to a configuration that runs a program. The GIT_CONFIG_*
// entries override every configuration file: no hooks, no fsmonitor program
// and no ssh command (false refuses). Reviews have no Git directory and keep
// their environment.
func GitEnvironment(workspace string) []string {
	return []string{
		"GIT_DIR=" + workspace + "/git", "GIT_WORK_TREE=" + workspace + "/repository",
		"GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=core.hooksPath", "GIT_CONFIG_VALUE_0=/dev/null",
		"GIT_CONFIG_KEY_1=core.fsmonitor", "GIT_CONFIG_VALUE_1=false",
		"GIT_CONFIG_KEY_2=core.sshCommand", "GIT_CONFIG_VALUE_2=false",
	}
}

// shadowedTools are the worker programs SCC, its tools and their shells
// resolve through PATH (SCC runs git and probes for bwrap by name; scc starts
// with "env node"). The toolchain directories come first on PATH, so a
// toolchain that ships one of them would replace the worker's own; such a
// run stops.
var shadowedTools = []string{"node", "git", "scc", "sh", "bash", "env", "bwrap", "busybox", "sed", "python3"}

// prepareToolchain checks the copied toolchain and creates the scratch
// directories. The copy was made by the init container; it is read-only.
func prepareToolchain(toolchainDirectory, scratchDirectory string, t *Toolchain) error {
	info, err := os.Lstat(toolchainDirectory)
	if err != nil || !info.IsDir() {
		return ErrInvalid
	}
	for _, dir := range t.Path {
		for _, tool := range shadowedTools {
			if _, err := os.Lstat(filepath.Join(toolchainDirectory, dir, tool)); !errors.Is(err, os.ErrNotExist) {
				return ErrInvalid
			}
		}
	}
	for _, name := range []string{"tmp", "cache"} {
		if os.Mkdir(filepath.Join(scratchDirectory, name), 0700) != nil {
			return ErrInvalid
		}
	}
	return nil
}

// launchPrompt is the prompt SCC runs: the review prompt for a review
// profile, the tool prompt when the generation is offered tools, and
// BuildPrompt otherwise.
func launchPrompt(a Assignment, policy string, p Profile) string {
	if p.Version == ReviewProfileVersion {
		return BuildReviewPrompt(a, policy, p.MaxSteps)
	}
	if ToolsEnabled(p, a.Tools) {
		return BuildToolPrompt(a, policy, p)
	}
	return BuildPrompt(a, policy)
}

// SummaryFile is SCC's run summary under a state directory. Tools are offered
// only to generations, whose state directory is WorkspaceDirectory.
func SummaryFile(stateDirectory string) string { return stateDirectory + "/run/summary.json" }

func sccArguments(p Profile, prompt, stateDirectory string) []string {
	args := []string{"chat", "-yq", "--prompt-file", prompt, "--no-commit", "--audit-log", stateDirectory + "/run/audit.jsonl", "--summary-file", SummaryFile(stateDirectory), "--max-seconds", strconv.Itoa(SCCSeconds(p)), "--max-steps", strconv.Itoa(p.MaxSteps)}
	if p.Version == ReviewProfileVersion {
		args[1] = "-q"
		args = append(args, "--role", "reviewer")
	}
	return args
}

// launchProfile parses the projected profile for an assignment and refuses,
// before any workspace effect, a repair the profile does not allow
// (RepairAllowed: review repair's maxRepairs 1 or the per-kind 2, and for a verification repair
// its own opt-in and a fenceable failure summary).
func launchProfile(a Assignment, profileRaw []byte) (Profile, error) {
	p, err := parseWorkloadProfile(profileRaw, a.ProfileSHA256)
	if err != nil || (a.Repair != nil && !RepairAllowed(a, p)) {
		return Profile{}, ErrInvalid
	}
	return p, nil
}
