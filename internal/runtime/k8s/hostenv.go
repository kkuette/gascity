package k8s

import (
	"path"
	"path/filepath"
	"strings"

	"github.com/gastownhall/gascity/internal/runtime"
)

// hostContextKeys names the controller's own process context. The controller
// inherits these from the host that runs it, so their values are host paths and
// identities that mean nothing inside a container; the image supplies its own
// (HOME and the passwd identity from the image, gc from /usr/local/bin). They
// are never forwarded from the controller environment. Extend the table only
// together with a test that names the new key.
//
//   - HOME, PATH, USER, LOGNAME: the controller's login context. PATH also
//     carries the directory of the controller binary (GC_BIN).
//   - GC_HOME, GC_BIN: controller state directory and generated binary path.
//   - The credential pointers name files on the controller host.
//
// Keys with the xdgPrefix are host context too.
var hostContextKeys = map[string]struct{}{
	"HOME":                           {},
	"PATH":                           {},
	"USER":                           {},
	"LOGNAME":                        {},
	"GC_HOME":                        {},
	"GC_BIN":                         {},
	"GOOGLE_APPLICATION_CREDENTIALS": {},
	"AWS_SHARED_CREDENTIALS_FILE":    {},
	"AWS_CONFIG_FILE":                {},
	"AWS_WEB_IDENTITY_TOKEN_FILE":    {},
}

// xdgPrefix marks the XDG base-directory variables, which the controller
// synthesizes from its own HOME.
const xdgPrefix = "XDG_"

// isHostContextKey reports whether name is controller process context that must
// not be forwarded from the controller environment.
func isHostContextKey(name string) bool {
	if _, ok := hostContextKeys[name]; ok {
		return true
	}
	return strings.HasPrefix(name, xdgPrefix)
}

// forwardedEnv returns the environment buildPodEnv consumes: cfgEnv without the
// controller's host context, plus every host-context key the operator authored
// in operatorEnv with the operator's value. A host-context key that reached
// cfgEnv some other way (the controller's own environment, a supervisor
// passthrough, generated plumbing) is dropped. Operator values are forwarded
// verbatim, including empty ones; nothing here parses or remaps them.
func forwardedEnv(cfgEnv, operatorEnv map[string]string) map[string]string {
	out := make(map[string]string, len(cfgEnv))
	for key, value := range cfgEnv {
		if !isHostContextKey(key) {
			out[key] = value
		}
	}
	for key, value := range operatorEnv {
		if isHostContextKey(key) {
			out[key] = value
		}
	}
	return out
}

// claudeConfigDir is the Claude configuration directory inside the pod. The
// pod env pins CLAUDE_CONFIG_DIR to it and the credential copy fills it, so
// both derive from this one value for any HOME, including an image with none.
func claudeConfigDir(linuxUsername string) string {
	if linuxUsername != "" {
		return "/home/" + linuxUsername + "/.claude"
	}
	return "/home/gcagent/.claude"
}

// podClaudeConfigDir is the Claude configuration directory the pod pins and
// seeds: the operator-declared CLAUDE_CONFIG_DIR when it sits on a volume the
// pod mounts, so the conversation transcript outlives the pod, else the
// pod-local claudeConfigDir.
//
// The declared value is taken from operatorEnv alone: the controller's own
// CLAUDE_CONFIG_DIR is a host path and never reaches the pod. It must be
// absolute and strictly below the mount_path of a writable volume_mounts entry;
// anything else (unset, relative, outside every volume, on a read-only volume)
// keeps the pod-local default. A dynamic LINUX_USERNAME keeps the default too:
// its agent starts under su -, which clears the container environment, so the
// pin would not reach Claude and the credentials and transcript would part ways.
func podClaudeConfigDir(operatorEnv map[string]string, linuxUsername string, mounts []runtime.K8sVolumeMount) string {
	if linuxUsername == "" {
		if dir := strings.TrimSpace(operatorEnv["CLAUDE_CONFIG_DIR"]); path.IsAbs(dir) {
			dir = path.Clean(dir)
			if writableMountHolding(dir, mounts) != "" {
				return dir
			}
		}
	}
	return claudeConfigDir(linuxUsername)
}

// writableMountHolding is the mount_path of the writable volume mount that
// holds dir, a clean absolute path: the mount whose mount_path dir is strictly
// below. When volumes nest, the longest mount_path holds it, since that volume
// is what the pod sees at dir. It is empty when no writable mount holds dir.
func writableMountHolding(dir string, mounts []runtime.K8sVolumeMount) string {
	holder := ""
	for _, mount := range mounts {
		if mount.ReadOnly {
			continue
		}
		if root := path.Clean(mount.MountPath); dir != root && (root == "/" || strings.HasPrefix(dir, root+"/")) && len(root) > len(holder) {
			holder = root
		}
	}
	return holder
}

// ConversationLocation is where a pod session's agent runs and where its keyed
// transcripts land, in the pod's and in the controller's path space.
type ConversationLocation struct {
	// AgentWorkDir is the pod path the entry command changes into, so the
	// directory the agent's project name derives from.
	AgentWorkDir string
	// ProjectsRoot is the controller-side <config dir>/projects the agent
	// writes its transcripts under, when the declared mounts put the config dir
	// on the city volume. It is empty when the controller cannot see that
	// directory: the config dir is pod-local, or on a declared volume that is
	// not the city's.
	//
	// It is a translation, not an observation. A volume the mounts do not
	// declare (an admission rule can mount one, per agent, below /workspace)
	// is invisible here: the translation then names only that volume's mount
	// point as the city volume shows it, where projects may be absent or
	// empty whatever the agent wrote. A caller therefore treats a translated
	// projects dir that does not exist as unknown, and also reads the
	// declared config dir as the pod names it (cmd/gc probeLaunchTranscript).
	ProjectsRoot string
}

// ControllerConversationLocation answers, for a launch of a pod session whose
// controller city is ctrlCity, where the agent runs and where its transcripts
// are, as the controller sees them. ok is false when the pod holds no city
// volume or ctrlCity is empty: the controller then has no mapping to offer and
// the caller keeps whatever it did before.
//
// It reuses projectedPodWorkDirForCity and podClaudeConfigDir, the functions
// buildPod uses, so the pod spec and the controller's probe cannot disagree.
// The city volume mounted at /workspace is the controller's own city, so a
// config dir that volume holds translates exactly to the same place under
// ctrlCity. A config dir held by another declared volume nested below
// /workspace is not the controller's city, so it names no root (ProjectsRoot
// stays empty); a volume nested below it that the mounts do not declare cannot
// be told apart from the city volume here (see ProjectsRoot). env is the launch environment (LINUX_USERNAME), operatorEnv the
// operator-declared one (CLAUDE_CONFIG_DIR), mounts the resolved volume mounts.
func ControllerConversationLocation(ctrlCity, workDir string, env, operatorEnv map[string]string, mounts []runtime.K8sVolumeMount) (ConversationLocation, bool) {
	ctrlCity = strings.TrimSpace(ctrlCity)
	if ctrlCity == "" || !hasCityVolume(mounts) {
		return ConversationLocation{}, false
	}
	loc := ConversationLocation{AgentWorkDir: projectedPodWorkDirForCity(ctrlCity, workDir)}
	dir := podClaudeConfigDir(operatorEnv, env["LINUX_USERNAME"], mounts)
	if writableMountHolding(dir, mounts) == podWorkspaceRoot {
		loc.ProjectsRoot = filepath.Join(ctrlCity, strings.TrimPrefix(dir, podWorkspaceRoot), "projects")
	}
	return loc, true
}
