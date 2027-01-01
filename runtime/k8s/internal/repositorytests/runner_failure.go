package repositorytests

// The runner's own failure codes (issue 958). When the runner fails itself
// (exit 1, as opposed to recording the test command's exit code as a result)
// it writes exactly one of these codes, with no other byte, to its
// container's termination message file (TerminationMessagePath, policy File).
// The kubelet copies that file into the container's terminated state, so the
// verifier can name the failed step after the pod's stderr is gone.
//
// Trust model: repository code runs as the same uid in the tests container
// and can write the file too. The verifier therefore accepts a message only
// when it is exactly a code of the container's role (RunnerFailureCode) and
// drops anything else. The code only refines the stop log's detail; it never
// changes a verdict, a stop, its stage or its metric, so a forged code can at
// most mislead the diagnosis.
const (
	// Both containers.
	RunnerFailureUsage = "usage"

	// The tests container (repository-tests run).
	RunnerFailureSettings         = "settings"
	RunnerFailurePodIdentity      = "pod-identity"
	RunnerFailureTreeNotReady     = "tree-not-ready"
	RunnerFailureTreeMismatch     = "tree-mismatch"
	RunnerFailureServicesNotReady = "services-not-ready"
	RunnerFailureIsolation        = "isolation"
	RunnerFailureRunCopy          = "run-copy"
	RunnerFailureRunError         = "run-error"
	RunnerFailureAnalysisCopy     = "analysis-copy"
	RunnerFailureAnalysisError    = "analysis-error"
	RunnerFailureResultWrite      = "result-write"
	// The format run (repository-tests format, issue #1512).
	RunnerFailureFormatCopy  = "format-copy"
	RunnerFailureFormatError = "format-error"

	// Finer reasons of a Runner refusal (RefusalReason), reported instead
	// of run-error or analysis-error when the runner knows them.
	RunnerFailureSetup              = "setup"
	RunnerFailureWorkingDir         = "working-dir"
	RunnerFailureLeftoverProcess    = "leftover-process"
	RunnerFailureReportPath         = "report-path"
	RunnerFailureReportUnreadable   = "report-unreadable"
	RunnerFailureReportNotRegular   = "report-not-regular"
	RunnerFailureReportTooLarge     = "report-too-large"
	RunnerFailureReportParse        = "report-parse"
	RunnerFailureReportTooManyTests = "report-too-many-tests"
	RunnerFailureReportNameTooLong  = "report-name-too-long"
	RunnerFailureReportNameIllegal  = "report-name-illegal"
	RunnerFailureReportTooDeep      = "report-too-deep"
	RunnerFailureReportTagTooLarge  = "report-tag-too-large"

	// The install-runner init container (repository-tests install).
	RunnerFailureInstallSource      = "install-source"
	RunnerFailureInstallDestination = "install-destination"
	RunnerFailureInstallCopy        = "install-copy"
)

// TerminationMessagePath is where the runner writes its failure code: the
// Kubernetes default, set explicitly in the workload with policy File (never
// FallbackToLogsOnError, which would copy repository output).
const TerminationMessagePath = "/dev/termination-log"

// Container names whose runner failure codes RunnerFailureCode accepts.
const (
	TestsContainer         = "tests"
	InstallRunnerContainer = "install-runner"
)

var runnerFailureCodes = map[string][]string{
	TestsContainer: {RunnerFailureUsage, RunnerFailureSettings, RunnerFailurePodIdentity, RunnerFailureTreeNotReady, RunnerFailureTreeMismatch,
		RunnerFailureServicesNotReady, RunnerFailureIsolation, RunnerFailureRunCopy, RunnerFailureRunError, RunnerFailureAnalysisCopy,
		RunnerFailureAnalysisError, RunnerFailureResultWrite, RunnerFailureSetup, RunnerFailureWorkingDir, RunnerFailureLeftoverProcess,
		RunnerFailureReportPath, RunnerFailureReportUnreadable, RunnerFailureReportNotRegular, RunnerFailureReportTooLarge,
		RunnerFailureReportParse, RunnerFailureReportTooManyTests, RunnerFailureReportNameTooLong, RunnerFailureReportNameIllegal,
		RunnerFailureReportTooDeep, RunnerFailureReportTagTooLarge, RunnerFailureFormatCopy, RunnerFailureFormatError},
	InstallRunnerContainer: {RunnerFailureUsage, RunnerFailureInstallSource, RunnerFailureInstallDestination, RunnerFailureInstallCopy},
}

// RunnerFailureCodes returns the codes the named container may report, in a
// fixed order, or nil for any other container.
func RunnerFailureCodes(container string) []string {
	return append([]string(nil), runnerFailureCodes[container]...)
}

// RunnerFailureCode returns message when it is exactly one of the named
// container's codes (no surrounding space, newline or other byte), or "".
func RunnerFailureCode(container, message string) string {
	for _, code := range runnerFailureCodes[container] {
		if message == code {
			return code
		}
	}
	return ""
}
