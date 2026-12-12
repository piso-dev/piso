package coolify

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Deploy plan validation.
//
// A deploy plan is what a worker proposes to a human: the project, the
// environment variables the code reads, and the resources to run, each with
// its compose document. Nothing here mutates Coolify. The validator answers
// one question -- would this plan work against the topology that is actually
// there? -- so the worker can fix its input before a human is asked to review
// it. A plan that fails validation is never shown as a proposal.
//
// The compose checks are deliberately shallow. Piso does not embed a YAML
// engine, so the validator reads the handful of facts it needs -- referenced
// variables, image pins, published host ports -- with anchored patterns. It is
// a screen, not a substitute for the reviewer reading the compose.

// PlanSeverity says whether a problem blocks the plan or only deserves a look.
type PlanSeverity string

const (
	PlanError   PlanSeverity = "error"
	PlanWarning PlanSeverity = "warning"
)

// PlanProblem is one thing wrong with a plan. Scope names the plan, an
// environment variable, or a resource so a worker can point at the field.
type PlanProblem struct {
	Severity PlanSeverity `json:"severity"`
	Scope    string       `json:"scope,omitempty"`
	Field    string       `json:"field,omitempty"`
	Message  string       `json:"message"`
}

// DeployPlan is the worker-authored plan a human reviews. It carries no secret
// value: an environment variable is declared by name and description, and the
// human supplies the value in the dashboard.
type DeployPlan struct {
	// Project is the human-readable project the resources belong to.
	Project string `json:"project"`
	// ProjectUUID is the Coolify project id, when the plan targets one that
	// already exists. Empty means the card asks the human to create it.
	ProjectUUID string `json:"projectUuid,omitempty"`
	// EnvVars are the variables the plan declares. Values are never carried.
	EnvVars []PlanEnvVar `json:"envVars,omitempty"`
	// Resources are the compose resources to run, in deploy order.
	Resources []PlanResource `json:"resources"`
}

// PlanEnvVar is one declared environment variable. Secret marks a value that
// must be entered and never returned; Required marks one that must be set
// before deploy.
type PlanEnvVar struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
	Secret      bool   `json:"secret,omitempty"`
	Default     string `json:"default,omitempty"`
}

// PlanResource is one compose document to run on one server.
type PlanResource struct {
	Name string `json:"name"`
	// Server names the target by uuid, Coolify name, or a Piso role. A role
	// with exactly one server resolves; an ambiguous role is refused.
	Server string `json:"server"`
	// Compose is the document itself, as the worker wrote it.
	Compose string `json:"compose"`
	// DeployOrder groups resources: lower groups deploy first, so data stores
	// come up before the applications that need them. Separate compose
	// documents cannot use depends_on across each other, so the order has to
	// live on the card.
	DeployOrder int `json:"order,omitempty"`
}

// PlanContext is the observed state a plan is validated against. The caller
// builds it from the read tools: the servers and their Piso roles, the team
// shared variable keys, and the resources already in the project.
type PlanContext struct {
	Servers []PlanServer
	Globals []PlanGlobal
	// Projects are the Coolify projects the connection can see. They let the
	// validator tell a new proposed project from an existing one.
	Projects []PlanProject
	// ExistingResources are names already present in the project. Reusing one
	// is a redeploy, not an error, so it is reported as a warning.
	ExistingResources []string
}

// PlanProject is one existing Coolify project.
type PlanProject struct {
	UUID string `json:"uuid"`
	Name string `json:"name"`
}

// PlanServer is one server's identity and the roles the operator assigned it.
type PlanServer struct {
	UUID  string   `json:"uuid"`
	Name  string   `json:"name,omitempty"`
	Roles []string `json:"roles,omitempty"`
	// PublicIP is the public IPv4 a plan's DNS step points an A record at.
	// PublicHost is a stable public hostname a CNAME can target when no public
	// IP is available. Either may be empty.
	PublicIP   string `json:"publicIp,omitempty"`
	PublicIPv6 string `json:"publicIpv6,omitempty"`
	PublicHost string `json:"publicHost,omitempty"`
}

// PlanGlobal is one team shared variable the plan may reference. The value is
// never part of it; Comment is the operator's description.
type PlanGlobal struct {
	Key     string `json:"key"`
	Comment string `json:"comment,omitempty"`
}

var (
	planNamePattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	planIdentifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	planVarPattern        = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
	planImageLine         = regexp.MustCompile(`(?m)^[ \t]*image:[ \t]*["']?([^"'\s#]+)`)
	planBuildLine         = regexp.MustCompile(`(?m)^[ \t]*build:`)
	planServicesKey       = regexp.MustCompile(`(?m)^services:[ \t]*$`)
	planPortEntry         = regexp.MustCompile(`(?m)^[ \t]*-[ \t]*["']?(\d+):(\d+)`)
)

// ValidatePlan returns every problem found, requiring the plan to be complete
// enough to execute. An empty result means the plan passed.
func ValidatePlan(plan DeployPlan, ctx PlanContext) []PlanProblem {
	return validatePlan(plan, ctx, true)
}

// ValidatePlanDraft is ValidatePlan for a plan still being authored: it checks
// every piece present but does not require a resource to exist yet, so a plan
// can be created and built up before it is submitted.
func ValidatePlanDraft(plan DeployPlan, ctx PlanContext) []PlanProblem {
	return validatePlan(plan, ctx, false)
}

// validatePlan returns every problem found. Problems are ordered: plan-wide
// first, then environment variables, then resources in plan order.
func validatePlan(plan DeployPlan, ctx PlanContext, requireResources bool) []PlanProblem {
	out := []PlanProblem{}

	project := strings.TrimSpace(plan.Project)
	if project == "" {
		out = append(out, PlanProblem{PlanError, "plan", "project", "a project name is required"})
	} else if !planNamePattern.MatchString(project) {
		out = append(out, PlanProblem{PlanError, "plan", "project", "project must be a lowercase slug (letters, digits, hyphens)"})
	} else if planUUID := strings.TrimSpace(plan.ProjectUUID); planUUID != "" {
		// An existing project is named by uuid; it must be one the connection
		// can see, or the plan points at a project that is not there.
		found := false
		for _, p := range ctx.Projects {
			if p.UUID == planUUID {
				found = true
				break
			}
		}
		if !found && len(ctx.Projects) > 0 {
			out = append(out, PlanProblem{PlanError, "plan", "projectUuid", "no project matches the supplied uuid"})
		}
	} else {
		for _, p := range ctx.Projects {
			if p.Name == project {
				out = append(out, PlanProblem{PlanWarning, "plan", "project", fmt.Sprintf("a project named %s already exists; pass its uuid to reuse it", project)})
				break
			}
		}
	}
	if requireResources && len(plan.Resources) == 0 {
		out = append(out, PlanProblem{PlanError, "plan", "resources", "a plan needs at least one resource"})
	}

	// Declared variables, by name. A duplicate is a mistake the code would
	// read twice, and shadowing a team global would silently change every
	// resource, not just this plan.
	declared := map[string]bool{}
	for i, v := range plan.EnvVars {
		scope := fmt.Sprintf("envVars[%d]", i)
		name := strings.TrimSpace(v.Name)
		if name == "" {
			out = append(out, PlanProblem{PlanError, scope, "name", "an environment variable needs a name"})
			continue
		}
		if !planIdentifierPattern.MatchString(name) {
			out = append(out, PlanProblem{PlanError, scope, "name", "environment variable name must be an identifier"})
		}
		if declared[name] {
			out = append(out, PlanProblem{PlanError, scope, "name", fmt.Sprintf("%s is declared more than once", name)})
		}
		declared[name] = true
		if isGlobalKey(ctx, name) {
			out = append(out, PlanProblem{PlanError, scope, "name", fmt.Sprintf("%s is a team shared variable; a project variable must not shadow it", name)})
		}
		if v.Secret && v.Default != "" {
			out = append(out, PlanProblem{PlanError, scope, "default", "a secret variable must not carry a default"})
		}
		if strings.TrimSpace(v.Description) == "" {
			out = append(out, PlanProblem{PlanWarning, scope, "description", "a description helps the reviewer know what to enter"})
		}
	}

	// Host ports already claimed on each server by this plan. Two resources
	// that publish the same host port on one server cannot both start.
	portsByServer := map[string]map[int]string{}

	existing := map[string]bool{}
	for _, name := range ctx.ExistingResources {
		existing[strings.TrimSpace(name)] = true
	}
	resourceNames := map[string]bool{}
	for i, r := range plan.Resources {
		scope := strings.TrimSpace(r.Name)
		if scope == "" {
			scope = fmt.Sprintf("resources[%d]", i)
		}
		name := strings.TrimSpace(r.Name)
		if name == "" {
			out = append(out, PlanProblem{PlanError, scope, "name", "a resource needs a name"})
		} else if !planNamePattern.MatchString(name) {
			out = append(out, PlanProblem{PlanError, scope, "name", "resource name must be a lowercase slug"})
		}
		if resourceNames[name] {
			out = append(out, PlanProblem{PlanError, scope, "name", fmt.Sprintf("%s is declared more than once", name)})
		}
		resourceNames[name] = true
		if name != "" && existing[name] {
			out = append(out, PlanProblem{PlanWarning, scope, "name", fmt.Sprintf("%s already exists in the project; this is a redeploy", name)})
		}
		if r.DeployOrder < 0 {
			out = append(out, PlanProblem{PlanError, scope, "deployOrder", "deployOrder must not be negative"})
		}

		serverUUID, serverErr := resolvePlanServer(ctx, r.Server)
		if strings.TrimSpace(r.Server) == "" {
			out = append(out, PlanProblem{PlanError, scope, "server", "a resource needs a server"})
		} else if serverErr != "" {
			out = append(out, PlanProblem{PlanError, scope, "server", serverErr})
		}

		compose := r.Compose
		if strings.TrimSpace(compose) == "" {
			out = append(out, PlanProblem{PlanError, scope, "compose", "a resource needs a compose document"})
		} else {
			if !planServicesKey.MatchString(compose) {
				out = append(out, PlanProblem{PlanError, scope, "compose", "the document has no top-level services: key"})
			}
			if !planImageLine.MatchString(compose) && !planBuildLine.MatchString(compose) {
				out = append(out, PlanProblem{PlanError, scope, "compose", "no service has an image or a build"})
			}
			// Every image must be pinned by digest. A moving tag is not the
			// revision the reviewer approved, so the plan refuses it.
			for _, image := range planImageLine.FindAllStringSubmatch(compose, -1) {
				ref := image[1]
				if !strings.Contains(ref, "@sha256:") {
					out = append(out, PlanProblem{PlanError, scope, "compose", fmt.Sprintf("image %s is not pinned by digest (use name@sha256:...)", ref)})
				}
			}
			// Every referenced variable must be declared here or be a team
			// global. An unresolved reference deploys a literal ${VAR}.
			for _, ref := range planVarRefs(compose) {
				if declared[ref] || isGlobalKey(ctx, ref) {
					continue
				}
				out = append(out, PlanProblem{PlanError, scope, "compose", fmt.Sprintf("${%s} is not declared and is not a team shared variable", ref)})
			}
			// Host-port collisions, only between resources on the same server.
			if serverErr == "" && serverUUID != "" {
				if portsByServer[serverUUID] == nil {
					portsByServer[serverUUID] = map[int]string{}
				}
				for _, port := range planHostPorts(compose) {
					if owner, taken := portsByServer[serverUUID][port]; taken {
						out = append(out, PlanProblem{PlanError, scope, "compose", fmt.Sprintf("host port %d on %s is already published by %s", port, serverLabel(ctx, serverUUID), owner)})
						continue
					}
					portsByServer[serverUUID][port] = scope
				}
			}
		}
	}
	return out
}

// PlanErrors keeps only the blocking problems.
func PlanErrors(problems []PlanProblem) []PlanProblem {
	out := []PlanProblem{}
	for _, p := range problems {
		if p.Severity == PlanError {
			out = append(out, p)
		}
	}
	return out
}

// planVarRefs returns the distinct ${VAR} names a compose references, in
// first-seen order.
func planVarRefs(compose string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, m := range planVarPattern.FindAllStringSubmatch(compose, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// planHostPorts returns the distinct host ports a compose publishes. Only the
// "HOST:CONTAINER" form names a host port; a bare container port is assigned
// by Docker and cannot collide.
func planHostPorts(compose string) []int {
	seen := map[int]bool{}
	out := []int{}
	for _, m := range planPortEntry.FindAllStringSubmatch(compose, -1) {
		var port int
		if _, err := fmt.Sscanf(m[1], "%d", &port); err != nil || port <= 0 || port > 65535 {
			continue
		}
		if !seen[port] {
			seen[port] = true
			out = append(out, port)
		}
	}
	sort.Ints(out)
	return out
}

func isGlobalKey(ctx PlanContext, key string) bool {
	for _, g := range ctx.Globals {
		if g.Key == key {
			return true
		}
	}
	return false
}

// ResolvePlanServer maps a resource's server reference to one server UUID. A
// reference may be a uuid, a Coolify name, or a Piso role. It returns the UUID
// and an error string, never both. The card uses it to turn a plan's server
// reference into the id Coolify needs.
func ResolvePlanServer(ctx PlanContext, ref string) (string, string) {
	return resolvePlanServer(ctx, ref)
}

// resolvePlanServer maps a resource's server reference to one server UUID. A
// reference may be a uuid, a Coolify name, or a Piso role. It returns the UUID
// and an error string, never both.
func resolvePlanServer(ctx PlanContext, ref string) (string, string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", ""
	}
	matches := map[string]bool{}
	for _, s := range ctx.Servers {
		if s.UUID == ref || s.Name == ref {
			matches[s.UUID] = true
			continue
		}
		for _, role := range s.Roles {
			if role == ref {
				matches[s.UUID] = true
				break
			}
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Sprintf("no server matches %q", ref)
	case 1:
		for uuid := range matches {
			return uuid, ""
		}
	}
	return "", fmt.Sprintf("%q matches more than one server; name the server by uuid", ref)
}

func serverLabel(ctx PlanContext, uuid string) string {
	for _, s := range ctx.Servers {
		if s.UUID == uuid {
			if s.Name != "" {
				return s.Name
			}
			return uuid
		}
	}
	return uuid
}
