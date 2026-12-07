package coolify

import (
	"strings"
	"testing"
)

func planContext() PlanContext {
	return PlanContext{
		Servers: []PlanServer{
			{UUID: "srv-app", Name: "application-1", Roles: []string{"application"}},
			{UUID: "srv-db", Name: "database-1", Roles: []string{"database"}},
		},
		Globals: []PlanGlobal{
			{Key: "SERVER_DB_IP", Comment: "internal IP of database-1"},
			{Key: "SMTP_HOST", Comment: "relay"},
		},
	}
}

func validPlan() DeployPlan {
	return DeployPlan{
		Project: "acme-shop",
		EnvVars: []PlanEnvVar{
			{Name: "DATABASE_PASSWORD", Description: "postgres password", Required: true, Secret: true},
			{Name: "LOG_LEVEL", Description: "app log level", Default: "info"},
		},
		Resources: []PlanResource{
			{
				Name: "api", Server: "application-1", DeployOrder: 1,
				Compose: "services:\n  api:\n    image: ghcr.io/acme/api@sha256:" + strings.Repeat("a", 64) + "\n    ports:\n      - \"8080:8080\"\n    environment:\n      DATABASE_URL: postgres://app:${DATABASE_PASSWORD}@${SERVER_DB_IP}:5432/shop\n      LOG_LEVEL: ${LOG_LEVEL}\n",
			},
			{
				Name: "db", Server: "database", DeployOrder: 0,
				Compose: "services:\n  db:\n    image: postgres@sha256:" + strings.Repeat("b", 64) + "\n    ports:\n      - \"5432:5432\"\n",
			},
		},
	}
}

func problems(ps []PlanProblem, severity PlanSeverity) []PlanProblem {
	out := []PlanProblem{}
	for _, p := range ps {
		if p.Severity == severity {
			out = append(out, p)
		}
	}
	return out
}

func hasProblem(ps []PlanProblem, sev PlanSeverity, substr string) bool {
	for _, p := range ps {
		if p.Severity == sev && strings.Contains(p.Message, substr) {
			return true
		}
	}
	return false
}

func TestValidatePlanAcceptsAValidPlan(t *testing.T) {
	got := ValidatePlan(validPlan(), planContext())
	if errs := problems(got, PlanError); len(errs) != 0 {
		t.Fatalf("unexpected errors: %+v", errs)
	}
}

func TestValidatePlanResolvesServerByUUIDNameOrRole(t *testing.T) {
	ctx := planContext()
	for _, ref := range []string{"srv-app", "application-1", "application"} {
		plan := validPlan()
		plan.Resources[0].Server = ref
		if uuid, errs := resolvePlanServer(ctx, ref); errs != "" || uuid != "srv-app" {
			t.Fatalf("server %q resolved to %q / %q", ref, uuid, errs)
		}
		got := ValidatePlan(plan, ctx)
		if hasProblem(got, PlanError, "no server matches") {
			t.Fatalf("valid server reference %q was refused", ref)
		}
	}
}

func TestValidatePlanRefusesUnknownAndAmbiguousServers(t *testing.T) {
	ctx := planContext()
	ctx.Servers = append(ctx.Servers, PlanServer{UUID: "srv-app-2", Name: "application-2", Roles: []string{"application"}})
	plan := validPlan()
	plan.Resources[0].Server = "database"
	// A role shared by two servers is ambiguous; a name that exists nowhere is
	// simply wrong.
	ambiguous := validPlan()
	ambiguous.Resources[0].Server = "application"
	got := ValidatePlan(ambiguous, ctx)
	if !hasProblem(got, PlanError, "matches more than one server") {
		t.Fatalf("ambiguous role was accepted: %+v", got)
	}
	unknown := validPlan()
	unknown.Resources[0].Server = "no-such-host"
	got = ValidatePlan(unknown, ctx)
	if !hasProblem(got, PlanError, "no server matches") {
		t.Fatalf("unknown server was accepted: %+v", got)
	}
}

func TestValidatePlanRequiresEveryReferenceToResolve(t *testing.T) {
	plan := validPlan()
	plan.Resources[0].Compose += "    MISSING: ${NOT_DECLARED}\n"
	got := ValidatePlan(plan, planContext())
	if !hasProblem(got, PlanError, "${NOT_DECLARED} is not declared") {
		t.Fatalf("unresolved reference was accepted: %+v", got)
	}
	// A team global resolves without being declared on the plan.
	if hasProblem(got, PlanError, "${SERVER_DB_IP}") {
		t.Fatalf("a team global was reported unresolved: %+v", got)
	}
}

func TestValidatePlanRefusesShadowingATeamGlobal(t *testing.T) {
	plan := validPlan()
	plan.EnvVars = append(plan.EnvVars, PlanEnvVar{Name: "SERVER_DB_IP", Description: "shadow", Default: "1.2.3.4"})
	got := ValidatePlan(plan, planContext())
	if !hasProblem(got, PlanError, "must not shadow") {
		t.Fatalf("shadowing a global was accepted: %+v", got)
	}
}

func TestValidatePlanPinsImagesAndParsesServices(t *testing.T) {
	plan := validPlan()
	plan.Resources[1].Compose = "services:\n  db:\n    image: postgres:16\n    ports:\n      - \"5432:5432\"\n"
	got := ValidatePlan(plan, planContext())
	if !hasProblem(got, PlanError, "not pinned by digest") {
		t.Fatalf("unpinned image was accepted: %+v", got)
	}

	noServices := validPlan()
	noServices.Resources[1].Compose = "version: \"3\"\n"
	got = ValidatePlan(noServices, planContext())
	if !hasProblem(got, PlanError, "no top-level services: key") {
		t.Fatalf("document without services was accepted: %+v", got)
	}
}

func TestValidatePlanDetectsHostPortCollisionsPerServer(t *testing.T) {
	plan := validPlan()
	plan.Resources = append(plan.Resources, PlanResource{
		Name: "worker", Server: "application-1", DeployOrder: 1,
		Compose: "services:\n  worker:\n    image: ghcr.io/acme/worker@sha256:" + strings.Repeat("c", 64) + "\n    ports:\n      - \"8080:9000\"\n",
	})
	got := ValidatePlan(plan, planContext())
	if !hasProblem(got, PlanError, "host port 8080") {
		t.Fatalf("host-port collision was accepted: %+v", got)
	}

	// The same host port on two different servers is not a collision.
	plan.Resources[len(plan.Resources)-1].Server = "database-1"
	got = ValidatePlan(plan, planContext())
	if hasProblem(got, PlanError, "host port 8080") {
		t.Fatalf("a cross-server port was reported as a collision: %+v", got)
	}
}

func TestValidatePlanSecretDefaultAndIdentityRules(t *testing.T) {
	plan := validPlan()
	plan.Project = "Not A Slug"
	plan.EnvVars = append(plan.EnvVars, PlanEnvVar{Name: "TOKEN", Description: "x", Secret: true, Default: "abc"})
	plan.EnvVars = append(plan.EnvVars, PlanEnvVar{Name: "bogus name", Description: "x"})
	got := ValidatePlan(plan, planContext())
	if !hasProblem(got, PlanError, "lowercase slug") {
		t.Fatalf("bad project slug accepted: %+v", got)
	}
	if !hasProblem(got, PlanError, "must not carry a default") {
		t.Fatalf("secret with a default accepted: %+v", got)
	}
	if !hasProblem(got, PlanError, "must be an identifier") {
		t.Fatalf("bad variable name accepted: %+v", got)
	}
}

func TestPlanErrorsKeepsOnlyBlockers(t *testing.T) {
	got := []PlanProblem{{PlanWarning, "res", "name", "w"}, {PlanError, "res", "server", "e"}}
	if len(PlanErrors(got)) != 1 {
		t.Fatalf("PlanErrors kept the wrong problems: %+v", PlanErrors(got))
	}
}
