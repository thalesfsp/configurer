package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kvz/logstreamer"
	"github.com/thalesfsp/concurrentloop"
	"github.com/thalesfsp/configurer/dotenv"
	"github.com/thalesfsp/configurer/provider"
	"github.com/thalesfsp/configurer/util"
	"github.com/thalesfsp/customerror/v2"
	"github.com/thalesfsp/mole/core"
	"github.com/thalesfsp/sypl/es/v2"
	"github.com/thalesfsp/sypl/v2"
	"github.com/thalesfsp/sypl/v2/fields"
	"github.com/thalesfsp/sypl/v2/flag"
	"github.com/thalesfsp/sypl/v2/level"
	"github.com/thalesfsp/sypl/v2/processor"
)

// Regex pattern for .env extensions (.env, .env.local, .env.prod, etc.)
var envRegex = regexp.MustCompile(`^\.env(\..+)?$`)

var newElasticsearchOutput = es.OutputWithDynamicIndex

// shouldUseElasticsearch reports whether the configured log outputs request the
// ElasticSearch output. The comma-separated list of outputs must contain the
// "elasticsearch" token as a substring.
func shouldUseElasticsearch(logOutputsStr string) bool {
	return strings.Contains(logOutputsStr, "elasticsearch")
}

type syncBuffer struct {
	buffer bytes.Buffer
	mutex  sync.Mutex
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	return b.buffer.Write(p)
}

func (b *syncBuffer) Len() int {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	return b.buffer.Len()
}

func (b *syncBuffer) ReadString(delimiter byte) (string, error) {
	return b.readString(delimiter, true)
}

func (b *syncBuffer) readString(delimiter byte, preservePartial bool) (string, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	line, err := b.buffer.ReadString(delimiter)
	if preservePartial && errors.Is(err, io.EOF) && line != "" {
		b.buffer.Reset()
		b.buffer.WriteString(line)
	}

	return line, err
}

func (b *syncBuffer) readRemaining() string {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	remaining := b.buffer.String()
	b.buffer.Reset()

	return remaining
}

func flushESBuffer(
	buffer *syncBuffer,
	final bool,
	logLine func(string),
	logReadError func(string, error),
) {
	for buffer.Len() > 0 {
		var (
			line string
			err  error
		)

		if final {
			line, err = buffer.readString('\n', false)
		} else {
			line, err = buffer.ReadString('\n')
		}

		if err != nil {
			if !errors.Is(err, io.EOF) {
				logReadError(line, err)
			}

			if final && line != "" {
				logLine(line)
			}

			return
		}

		logLine(line)
	}
}

// CommandArgs represents the command and its arguments.
type CommandArgs struct {
	// Arguments to pass to the command.
	Args []string `json:"args"`

	// Command to run.
	Command string `json:"command"`
}

func flatMap(aMap map[string]interface{}) map[string]interface{} {
	flattened := make(map[string]interface{})

	for key, val := range aMap {
		switch concreteVal := val.(type) {
		case map[string]interface{}:
			nested := flatMap(concreteVal)
			for nestedKey, nestedVal := range nested {
				flattened[key+"."+nestedKey] = nestedVal
			}
		case []interface{}:
			if arrayVal, ok := parseArray(concreteVal); ok {
				flattened[key] = arrayVal
			}
		default:
			flattened[key] = val
		}
	}

	return flattened
}

func parseArray(anArray []interface{}) ([]interface{}, bool) {
	for i, val := range anArray {
		switch concreteVal := val.(type) {
		case map[string]interface{}:
			mappedVal := flatMap(concreteVal)
			anArray[i] = mappedVal
		case []interface{}:
			if arrayVal, ok := parseArray(concreteVal); ok {
				anArray[i] = arrayVal
			} else {
				return nil, false
			}
		}
	}

	return anArray, true
}

// Splits the command from the arguments.
//
//nolint:intrange
func splitCmdFromArgs(args []string) (string, []string) {
	var (
		command   string
		arguments []string
	)

	for i := 0; i < len(args); i++ {
		if i == 0 {
			command = args[i]
		} else {
			arguments = append(arguments, args[i])
		}
	}

	return command, arguments
}

// ElasticSearchConfig represents the ElasticSearch configuration.
type ElasticSearchConfig struct {
	// Addresses is the list of addresses to connect to. Defaults to
	// "http://localhost:9200".
	Addresses []string `json:"addresses"`

	// APIKey is one way of authenticating to the ElasticSearch cluster using
	// ElasticSearch API Key.
	APIKey string `json:"apiKey,omitempty"`

	// CloudID is one way of authenticating to the ElasticSearch cluster using
	// Elastic Cloud.
	CloudID string `json:"cloudId,omitempty"`

	// Index to write events to. Defaults to "configurer".
	Index string `json:"index"`

	// Password and Username are one way of authenticating to the ElasticSearch
	// cluster.
	Password string `json:"password,omitempty"`
	Username string `json:"username,omitempty"`

	// ServiceToken is one way of authenticating to the ElasticSearch cluster.
	ServiceToken string `json:"serviceToken,omitempty"`
}

// Run the command and properly handle signals.
//
//nolint:funlen,nestif,gocognit
func runCommand(
	p provider.IProvider,
	command string,
	arguments []string,
	combinedOutput bool,
) int {
	// The structured command to run.
	c := exec.Command(command, arguments...)

	// Builds the command and arguments string - for logging purposes only.
	cmdAndArgs := command + " " + strings.Join(arguments, " ")

	// Default log outputs.
	c.Stdin = os.Stdin
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr

	// Default combined settings.
	if combinedOutput {
		finalCmdAndArgs := cmdAndArgs

		if len(arguments) > 0 {
			finalCmdAndArgs += " "
		}

		logger := log.New(os.Stdout, finalCmdAndArgs, log.LstdFlags)

		// Setup a streamer that will pipe `stderr`.
		logStreamerErr := logstreamer.NewLogstreamer(logger, "stderr", true)
		defer logStreamerErr.Close()

		// Setup a streamer that will pipe to `stdout`.
		logStreamerOut := logstreamer.NewLogstreamer(logger, "stdout", false)
		defer logStreamerOut.Close()

		c.Stderr = logStreamerErr
		c.Stdout = logStreamerOut
	}

	// Signal handling setup
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	childDone := make(chan struct{})
	shutdownStarted := make(chan struct{})

	//////
	// Redirect output.
	//////

	logOutputsStr := strings.Join(logOutputs, ",")

	if logOutputsStr != "" {
		cliLogger.Debugln("directing output to", logOutputsStr)
	}

	var esFlusherDone <-chan struct{}

	if shouldUseElasticsearch(logOutputsStr) {
		bufStdOut := new(syncBuffer)
		bufStdErr := new(syncBuffer)

		cliLogger.Debugln("setting up elasticsearch output")

		var esConfig ElasticSearchConfig

		if logSettings == "" {
			// `Fatal` instead of `1` because it's a configuration error, no the
			// command's error.
			cliLogger.Fatalln("missing log settings")
		}

		if err := json.Unmarshal([]byte(logSettings), &esConfig); err != nil {
			// `Fatal` instead of `1` because it's a configuration error, no the
			// command's error.
			cliLogger.Fatalln("failed to parse log settings", err)
		}

		// Validation.
		if esConfig.Index == "" {
			cliLogger.Fatalln("elasticsearch output is specified but index is missing")
		}

		if len(esConfig.Addresses) == 0 {
			cliLogger.Warnln("elasticsearch output is specified but addresses are missing. Using default address: http://localhost:9200")

			esConfig.Addresses = []string{"http://localhost:9200"}
		}

		esOutput := newElasticsearchOutput(
			func() string {
				return fmt.Sprintf("%s-%s", esConfig.Index, time.Now().Format("2006-01"))
			},
			es.Config{
				Addresses:    esConfig.Addresses,
				APIKey:       esConfig.APIKey,
				CloudID:      esConfig.CloudID,
				Password:     esConfig.Password,
				ServiceToken: esConfig.ServiceToken,
				Username:     esConfig.Username,
			},
			level.Info,
			// Force the output to be printed.
			processor.Flagger(flag.Force),
		)

		l := sypl.New(fmt.Sprintf("configurer-%d", time.Now().Unix()), esOutput).SetFields(fields.Fields{
			"command": command,
			"args":    arguments,
		})

		cliLogger.Debugln("elasticsearch output set up")

		// Builds the prefix.
		if combinedOutput {
			for _, o := range l.GetOutputs() {
				o.AddProcessors(processor.Tagger("combined"))
			}
		}

		l.SetDefaultIoWriterLevel(level.Info)

		flushStdOut := func(final bool) {
			flushESBuffer(
				bufStdOut,
				final,
				func(line string) {
					// If line is JSON, try to parse it as unstructured and log that.
					jsonMap := map[string]interface{}{}

					if err := json.Unmarshal([]byte(line), &jsonMap); err == nil {
						flattened := flatMap(jsonMap)

						l.PrintWithOptions(level.Info, line, sypl.WithFields(flattened))
					} else {
						l.Info(line)
					}

					cliLogger.Debugln("flushed stdout", len(line), "buffer")
				},
				func(line string, err error) {
					l.PrintWithOptions(
						level.Error,
						"failed to read stdout buffer",
						sypl.WithField("error", err),
						sypl.WithField("line", line),
					)
				},
			)
		}

		flushStdErr := func(final bool) {
			flushESBuffer(
				bufStdErr,
				final,
				func(line string) {
					l.Error(line)

					cliLogger.Debugln("flushed stderr", len(line), "buffer")
				},
				func(line string, err error) {
					l.PrintWithOptions(
						level.Error,
						"failed to read stderr buffer",
						sypl.WithField("error", err),
						sypl.WithField("line", line),
					)
				},
			)
		}

		// Create a multi-writer for Stdout
		stdoutMultiWriter := io.MultiWriter(os.Stdout, bufStdOut)

		// Create a multi-writer for Stderr
		stderrMultiWriter := io.MultiWriter(os.Stderr, bufStdErr)

		c.Stdin = os.Stdin
		c.Stdout = stdoutMultiWriter
		c.Stderr = stderrMultiWriter

		// Start a goroutine for periodic flushing.
		flusherDone := make(chan struct{})
		esFlusherDone = flusherDone

		go func() {
			defer close(flusherDone)

			// Flush every 1 second.
			flushStdOut(false)
			flushStdErr(false)

			ticker := time.NewTicker(flushInterval)
			defer ticker.Stop()

			for {
				select {
				case <-shutdownStarted:
					flushStdOut(true)
					flushStdErr(true)

					return
				case <-childDone:
					flushStdOut(true)
					flushStdErr(true)

					return
				case <-ticker.C:
					flushStdOut(false)
					flushStdErr(false)
				}
			}
		}()
	}

	// Start command.
	if err := c.Start(); err != nil {
		cliLogger.Errorlnf("error running command: %s", err)

		close(childDone)
		if esFlusherDone != nil {
			<-esFlusherDone
		}

		return 1
	}

	go func() {
		s := <-stop
		close(shutdownStarted)
		c.Process.Signal(s)

		timer := time.NewTimer(shutdownTimeout)
		defer timer.Stop()

		select {
		case <-childDone:
			return
		case <-timer.C:
			if err := c.Process.Kill(); err == nil {
				handleCommandKill(p)
			}
		}
	}()

	// Wait for the command to finish.
	err := c.Wait()
	close(childDone)
	if esFlusherDone != nil {
		<-esFlusherDone
	}

	if err != nil {
		cliLogger.Errorlnf("error running command: %s", err)

		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			handleNonZeroExit(p, c, cmdAndArgs)

			return exitError.ExitCode()
		}

		return 1
	}

	// Handle non-zero exit codes
	handleNonZeroExit(p, c, cmdAndArgs)

	// Exit with the same exit code as the command.
	return c.ProcessState.ExitCode()
}

func handleCommandKill(p provider.IProvider) {
	if p != nil {
		p.GetLogger().Errorlnf(
			"command killed after exceeding timeout of %s",
			shutdownTimeout,
		)
	} else {
		cliLogger.Errorlnf(
			"command killed after exceeding timeout of %s",
			shutdownTimeout,
		)
	}

	os.Exit(1)
}

func handleNonZeroExit(p provider.IProvider, c *exec.Cmd, cmdArgs string) {
	if c.ProcessState.ExitCode() != 0 {
		if p != nil {
			p.GetLogger().PrintWithOptions(
				level.Error,
				"command exited with non-zero exit code",
				sypl.WithFields(map[string]interface{}{
					"command":  cmdArgs,
					"exitCode": c.ProcessState.ExitCode(),
				}),
			)
		} else {
			cliLogger.Errorlnf(
				"command exited with non-zero exit code, command: %s, exitCode: %d",
				cmdArgs,
				c.ProcessState.ExitCode(),
			)
		}
	}
}

// ConcurrentRunner runs the commands concurrently.
func ConcurrentRunner(p provider.IProvider, cmds []string, args []string) {
	if len(cmds) == 0 {
		command, arguments := splitCmdFromArgs(args)

		// Nothing to exec (e.g., a pure --dump/--override with no trailing
		// command). The provider has already loaded and dumped its values, so
		// exit successfully instead of failing with "exec: no command".
		if command == "" {
			// Wait for any output to be flushed.
			time.Sleep(flushInterval)

			os.Exit(0)
		}

		exitCode := runCommand(p, command, arguments, false)

		// Wait for any output to be flushed.
		time.Sleep(flushInterval)

		os.Exit(exitCode)
	}

	ca := []CommandArgs{}

	for _, command := range cmds {
		// Split command from arguments.
		cmdArgs := strings.Split(command, " ")

		c, a := splitCmdFromArgs(cmdArgs)

		ca = append(ca, CommandArgs{
			Command: c,
			Args:    a,
		})
	}

	// Run sequentially.
	if execMode == "sequential" {
		for _, c := range ca {
			if exitCode := runCommand(p, c.Command, c.Args, true); exitCode != 0 {
				os.Exit(exitCode)
			}

			cliLogger.Debuglnf("Command run successfully, waiting %s for the next command to run", sequentialDelay)

			time.Sleep(sequentialDelay)

			cliLogger.Debuglnf("Waited successfully, running the next command")
		}

		// Wait for any output to be flushed.
		time.Sleep(flushInterval)

		os.Exit(0)
	}

	if _, errs := concurrentloop.Map(context.Background(), ca, func(ctx context.Context, ca CommandArgs) (bool, error) {
		if exitCode := runCommand(p, ca.Command, ca.Args, true); exitCode != 0 {
			return false, customerror.NewFailedToError(
				"run command",
				customerror.WithField("command", ca.Command),
				customerror.WithField("args", ca.Args),
			)
		}

		return true, nil
	}); len(errs) > 0 {
		if p != nil {
			p.GetLogger().PrintlnPretty(level.Error, errs)
		} else {
			cliLogger.PrintlnPretty(level.Error, errs)
		}

		os.Exit(1)
	}

	// Wait for any output to be flushed.
	time.Sleep(flushInterval)

	os.Exit(0)
}

// DumpToFile dumps the final loaded values to a file. Extension is used to
// determine the format.
func DumpToFile(file *os.File, finalValues map[string]string, rawValue bool) error {
	extension := filepath.Ext(file.Name())

	switch {
	case envRegex.MatchString(extension):
		if err := util.DumpToEnv(file, finalValues, rawValue); err != nil {
			return err
		}
	case extension == ".json":
		if err := util.DumpToJSON(file, finalValues); err != nil {
			return err
		}
	case extension == ".yaml" || extension == ".yml":
		if err := util.DumpToYAML(file, finalValues); err != nil {
			return err
		}
	default:
		log.Fatalln("invalid file extension, allowed: .env.*, .json, .yaml | .yml")
	}

	return nil
}

// CreateBridge creates a bridge.
func CreateBridge() {
	bridgeLogger.PrintlnWithOptions(
		level.Info,
		"Creating bridge",
		sypl.WithField("destination", bridgeStartConfig.Destination.String()),
		sypl.WithField("server", bridgeStartConfig.Server.String()),
		sypl.WithField("source", bridgeStartConfig.Source.String()),
	)

	if bridgeStartConfig.Insecure {
		bridgeLogger.Infoln("Ignoring machine's `known_hosts` file (`insecure` is set to `true`)")
	}

	client := core.New(bridgeStartConfig)

	if err := client.Start(); err != nil {
		bridgeLogger.Fatalln("failed to start client", err)
	}
}

func waitForBridgeReady(address string, timeout, interval time.Duration) error {
	deadline := time.Now().Add(timeout)

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return customerror.NewFailedToError(
				"connect to bridge before timeout",
				customerror.WithField("address", address),
				customerror.WithField("timeout", timeout),
			)
		}

		conn, err := net.DialTimeout("tcp", address, remaining)
		if err == nil {
			conn.Close()

			return nil
		}

		wait := min(interval, time.Until(deadline))
		if wait > 0 {
			time.Sleep(wait)
		}
	}
}

// ValidateConnection validates the connection.
func ValidateConnection() {
	bridgeLogger.Infolnf("Validating connection (set `validate-connection` to `false` to disable this)")

	attempts := 0

	maxAttempts := bridgeRetryMaxAttempts

	for {
		conn, err := net.Dial("tcp", bridgeStartConfig.Source.String())
		if err == nil {
			conn.Close()

			break
		}

		attempts++

		if attempts >= maxAttempts {
			bridgeLogger.Fatallnf(
				"Failed to connect to %s, %d attempts",
				bridgeStartConfig.Source.String(),
				maxAttempts,
			)
		}

		time.Sleep(bridgeRetryDelay)
	}

	bridgeLogger.Infoln("Connection validated, you're good to go!")
}

// RunnerBridge runs the bridge and command.
func RunnerBridge(args []string) {
	waitUntilReady := func() {
		if !bridgeValidateConnection {
			time.Sleep(bridgeRetryDelay)

			return
		}

		bridgeLogger.Infolnf("Validating connection (set `validate-connection` to `false` to disable this)")

		if err := waitForBridgeReady(
			bridgeStartConfig.Source.String(),
			bridgePostConnectionDelay,
			bridgeRetryDelay,
		); err != nil {
			bridgeLogger.Fatalln("Failed to validate connection", err)
		}

		bridgeLogger.Infoln("Connection validated, you're good to go!")
	}

	// If no args are provided, just create the bridge.
	if len(args) == 0 {
		go waitUntilReady()

		CreateBridge()

		return
	}

	// Create the bridge in background.
	go func() {
		CreateBridge()
	}()

	waitUntilReady()

	command, arguments := splitCmdFromArgs(args)

	bridgeLogger.PrintlnWithOptions(
		level.Info,
		"Running command",
		sypl.WithField("cmd", command),
	)

	os.Exit(runCommand(nil, command, arguments, false))
}

// LoadFromText loads configuration data from a text source and returns an
// instance of the provider and a map of the loaded data.
//
// The function takes the following parameters:
// - shouldOverride: Override the current env var values with loaded ones. The
// default behaviour is the current env var values take precedence.
// - rawValue: If set, will not parse (escaping sequecence, etc) values.
// - contentFormat: A string specifying the format of the content to be loaded
// (e.g., "json", "yaml", "xml").
// - data: A string containing the actual content to be loaded.
//
// The function returns an instance of the provider (implementing the IProvider
// interface) and a map[string]interface{} containing the loaded data.
// If an error occurs during the loading process, the function will log the
// error and terminate the program.
func LoadFromText(
	shouldOverride, rawValue bool,
	contentFormat, data string,
) (provider.IProvider, error) {
	dotEnvProvider, err := dotenv.New(shouldOverride, rawValue, "noop.env")
	if err != nil {
		return nil, err
	}

	m, err := util.ParseFromText(context.Background(), contentFormat, data)
	if err != nil {
		return nil, err
	}

	for k, v := range m {
		if _, err := provider.ExportToEnvVar(dotEnvProvider, k, v); err != nil {
			return nil, err
		}
	}

	return dotEnvProvider, nil
}
