package py

// ExecutableEnv is executableEnv, for the tests that start this test binary as
// sys.executable themselves.
const ExecutableEnv = executableEnv

// RegisteredStdlibZip returns the zip registered with RegisterStdlibZip (the test
// image's embedded stdlib), or nil if the registered stdlib is not a zip.
func RegisteredStdlibZip() []byte {
	if t := registeredStdlib.Load(); t != nil {
		return t.zip
	}
	return nil
}
