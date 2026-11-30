// Package osutil holds the platform-specific ways the client starts its own processes.
package osutil

// DetachedChildEnv is set to "1" in the environment of every process BackgroundCommand starts on
// Windows. A tray started with plain `-gui` from a console re-launches itself detached (#2610);
// the re-launched copy sees this and runs, rather than re-launching again.
const DetachedChildEnv = "LFT_DETACHED_CHILD"
