package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// One daemon answers clients of several languages at once, so a refusal is
// worded for the request it answers: by Accept-Language, by the `language`
// query parameter where a request cannot carry a header (an event stream),
// and in English for no language or one no catalog serves, which is what
// every older client reads.
func TestRefusalsAreWordedInTheLanguageOfEachRequest(t *testing.T) {
	t.Setenv(core.InstanceEnv, "")
	refuse := func(context.Context, *serverState, *http.Request) (*Response, error) {
		return nil, core.RefusalPreconditionf("Settings").WithCode("test_refusal")
	}
	fail := func(context.Context, *serverState, *http.Request) (*Response, error) {
		return nil, ApiFailureNotFoundf("Settings")
	}
	plain := func(context.Context, *serverState, *http.Request) (*Response, error) {
		return nil, core.RefusalPrecondition("Settings")
	}
	// The phone surface's own error type carries a refusal's words and its
	// own constructor's.
	rejected := func(context.Context, *serverState, *http.Request) (*Response, error) {
		return nil, ActionOutcomeRefused{Refusal: core.RefusalPreconditionf("Settings").WithCode("test_refusal")}.rejection()
	}
	failed := func(context.Context, *serverState, *http.Request) (*Response, error) {
		return nil, ActionOutcomeFailed{Reference: "4321-9"}.rejection()
	}
	phone := func(context.Context, *serverState, *http.Request) (*Response, error) {
		return nil, apiErrorBadRequestf("Settings")
	}
	resume := func(context.Context, *serverState, *http.Request) (*Response, error) {
		return nil, resumeRefusal(&ViewerSession{ResumeRefusals: map[string]l10n.Message{
			"ssh-bare": ResumeRefusalWords(core.RefusalUnusableMsg(
				l10n.Msg("this session opens %s on %s; resume it on a bare target on that host", "/srv/project", "dev@builder"),
			)),
		}}, "ssh-bare")
	}
	// A session with nothing to resume from is refused with its way out and
	// its launch error, which is worded too when it was made in pieces.
	missingSource := func(context.Context, *serverState, *http.Request) (*Response, error) {
		launchError := l10n.Msg("Settings")
		return nil, missingResumeSource(&ViewerSession{
			ID:               "session-1",
			Lifecycle:        sessionruntime.ViewerLifecycleCategoryFailed,
			Capabilities:     ViewerSessionCapabilities{Destroy: true},
			LaunchError:      ptr(launchError.English()),
			LaunchErrorWords: &launchError,
		})
	}
	// A prompt to a failed session is refused with both ways out and its
	// launch error, which is worded too when it was made in pieces.
	failedPrompt := func(context.Context, *serverState, *http.Request) (*Response, error) {
		launchError := l10n.Msg("Settings")
		return nil, promptRefusal(&ViewerSession{
			ID:               "session-1",
			Lifecycle:        sessionruntime.ViewerLifecycleCategoryFailed,
			HasCheckpoint:    true,
			ResumeSource:     true,
			Capabilities:     ViewerSessionCapabilities{Resume: true, Destroy: true},
			LaunchError:      ptr(launchError.English()),
			LaunchErrorWords: &launchError,
		})
	}
	// A sub-agent selection that fails says which configuration it came
	// from, in the words of the failure it wraps and with its code (#2989).
	// A failure that is not the caller's, such as a handoff, answers as it is.
	selection := func(policy *core.SubagentPolicy, failure error) Handler {
		return func(ctx context.Context, _ *serverState, _ *http.Request) (*Response, error) {
			backend := &fakeSelectionBackend{
				config:        core.SubagentConfig{Straightforward: []core.SubagentChoice{{Model: "sonnet"}}},
				candidatesErr: failure,
			}
			_, err := ResolveSubagentPolicySelection(ctx, CandidateHost{}, backend, "parent", policy, core.SubagentTaskTypeStraightforward)
			return nil, err
		}
	}
	coded := core.RefusalPreconditionf("Settings").WithCode("test_refusal")
	overridden := &core.SubagentPolicy{Mode: core.SubagentPolicyMjolnir, Straightforward: &core.SubagentChoice{Model: "sonnet"}}
	// Daemon code that answers a server helper's failure as its own error
	// keeps its words and code (#3004), with what was being chosen ahead.
	fromFailure := func(failure *ApiFailure) Handler {
		return func(context.Context, *serverState, *http.Request) (*Response, error) {
			return nil, RefusalFromFailure(failure, l10n.Msg("reviewer model %s", "luna"))
		}
	}
	code := "test_refusal"
	oversized := func(_ context.Context, _ *serverState, r *http.Request) (*Response, error) {
		_, err := ExtractBytes(r)
		return nil, err
	}
	handler := NewRouter().
		Route(http.MethodGet, "/refuse", refuse).
		Route(http.MethodGet, "/fail", fail).
		Route(http.MethodGet, "/plain", plain).
		Route(http.MethodGet, "/rejected", rejected).
		Route(http.MethodGet, "/failed", failed).
		Route(http.MethodGet, "/phone", phone).
		Route(http.MethodGet, "/resume-refusal", resume).
		Route(http.MethodGet, "/missing-resume-source", missingSource).
		Route(http.MethodGet, "/prompt-refusal", failedPrompt).
		Route(http.MethodGet, "/subagent-config", selection(mjolnirPolicy(), coded)).
		Route(http.MethodGet, "/subagent-override", selection(overridden, coded)).
		Route(http.MethodGet, "/subagent-handoff", selection(mjolnirPolicy(), ApiFailureHandoff())).
		Route(http.MethodGet, "/daemon-refusal", fromFailure(ApiFailureUnavailablef("Settings").WithCode(&code))).
		Route(http.MethodGet, "/daemon-handoff", fromFailure(ApiFailureHandoff())).
		Route(http.MethodPost, "/oversized", oversized, namedBodyLimit(8)).
		Layer(requestLanguage).
		Serve(&serverState{})
	type call struct{ target, language string }
	body := func(c call) string {
		headers := map[string]string{}
		target := c.target
		switch {
		case strings.HasPrefix(c.language, "?"):
			target += c.language
		case c.language != "":
			headers["Accept-Language"] = c.language
		}
		return getWith(handler, target, headers).Body.String()
	}
	for _, test := range []struct {
		call call
		want string
	}{
		{call{"/refuse", ""}, `"error":"Settings"`},
		{call{"/refuse", "fr"}, `"error":"Paramètres"`},
		{call{"/refuse", "fr-CA,fr;q=0.9,en;q=0.8"}, `"error":"Paramètres"`},
		{call{"/refuse", "es-MX"}, `"error":"Configuración"`},
		{call{"/refuse", "pt-BR"}, `"error":"Configurações"`},
		{call{"/refuse", "?language=fr"}, `"error":"Paramètres"`},
		{call{"/refuse", "de-DE"}, `"error":"Settings"`},
		{call{"/refuse", "not a language"}, `"error":"Settings"`},
		{call{"/fail", "fr"}, `"error":"Paramètres"`},
		// A refusal made from a sentence alone is English for everyone.
		{call{"/plain", "fr"}, `"error":"Settings"`},
		{call{"/rejected", "fr"}, `"error":"Paramètres","code":"test_refusal"`},
		{call{"/failed", "fr"}, `"error":"le contrôleur n'a pas pu démarrer cette action : L'opération de cycle de vie n'a pas pu se terminer. Relancez l'action ; si l'environnement d'exécution est indisponible, reprenez d'abord la session pour le réparer. Référence 4321-9."`},
		{call{"/phone", "es"}, `"error":"Configuración"`},
		{call{"/phone", ""}, `"error":"Settings"`},
		{call{"/subagent-config", ""}, `"error":"[subagents.straightforward]: Settings","code":"test_refusal"`},
		{call{"/subagent-config", "fr"}, `"error":"[subagents.straightforward] : Paramètres","code":"test_refusal"`},
		{call{"/subagent-override", ""}, `"error":"session --subagent-straightforward override: Settings","code":"test_refusal"`},
		{call{"/subagent-override", "fr"}, `"error":"remplacement --subagent-straightforward de la session : Paramètres","code":"test_refusal"`},
		{call{"/daemon-refusal", ""}, `"error":"reviewer model luna: Settings","code":"test_refusal"`},
		{call{"/daemon-refusal", "fr"}, `"error":"modèle de relecteur luna : Paramètres","code":"test_refusal"`},
		{call{"/resume-refusal", "fr"}, `"error":"cette session ne peut pas reprendre sur la cible « ssh-bare » : cette session ouvre /srv/project sur dev@builder ; reprenez-la sur une cible bare de cet hôte"`},
		{call{"/missing-resume-source", ""}, "\"error\":\"this session has no checkpoint to resume from, because it failed before it saved one. Remove it with `mj destroy --session session-1`. It failed with: Settings\""},
		{call{"/missing-resume-source", "fr"}, "\"error\":\"cette session n'a aucun point de contrôle à partir duquel reprendre, car elle a échoué avant d'en enregistrer un. Supprimez-la avec `mj destroy --session session-1`. Elle a échoué avec l'erreur : Paramètres\""},
		{call{"/missing-resume-source", "es"}, "\"error\":\"esta sesión no tiene ningún punto de control desde el que reanudar, porque falló antes de guardar uno. Elimínala con `mj destroy --session session-1`. Falló con el error: Configuración\""},
		{call{"/prompt-refusal", ""}, "\"error\":\"this session failed, so it cannot take a prompt; resume it with `mj resume --session session-1` or remove it with `mj destroy --session session-1`. It failed with: Settings\""},
		{call{"/prompt-refusal", "fr"}, "\"error\":\"cette session a échoué, elle ne peut donc pas recevoir de prompt ; reprenez-la avec `mj resume --session session-1` ou supprimez-la avec `mj destroy --session session-1`. Elle a échoué avec l'erreur : Paramètres\""},
		{call{"/prompt-refusal", "es"}, "\"error\":\"esta sesión falló, así que no puede recibir un prompt; reanúdala con `mj resume --session session-1` o elimínala con `mj destroy --session session-1`. Falló con el error: Configuración\""},
	} {
		if got := body(test.call); !strings.Contains(got, test.want) {
			t.Errorf("%+v answered %s, want %s", test.call, got, test.want)
		}
	}
	if response := getWith(handler, "/subagent-handoff", map[string]string{"Accept-Language": "fr"}); response.Code != http.StatusServiceUnavailable ||
		!strings.Contains(response.Body.String(), `"code":"daemon_handoff"`) || strings.Contains(response.Body.String(), "[subagents.") {
		t.Errorf("a handoff during sub-agent selection answered %d %s, want it unwrapped", response.Code, response.Body.String())
	}
	if response := getWith(handler, "/daemon-handoff", map[string]string{"Accept-Language": "fr"}); response.Code != http.StatusServiceUnavailable ||
		!strings.Contains(response.Body.String(), `"code":"daemon_handoff"`) || response.Header().Get("Retry-After") != "1" || response.Header().Get(UpgradeHeader) != "pending" {
		t.Errorf("a handoff the daemon answered as its own error answered %d %v %s, want the handoff", response.Code, response.Header(), response.Body.String())
	}
	// What an agent reads is the failure's English sentence, without a status.
	if got := RefusalFromFailure(ApiFailureConflictf("Settings"), l10n.Message{}).Error(); got != "Settings" {
		t.Errorf("an agent reads %q, want Settings", got)
	}
	// A handoff answers as it is, without the subject, whichever form it came in.
	subject := l10n.Msg("reviewer model %s", "luna")
	for _, handoff := range []error{ApiFailureHandoff(), core.UpgradeHandoffWaitingRefusal()} {
		got := RefusalFromFailure(handoff, subject)
		refusal, ok := core.RefusalOf(got)
		if code, _ := refusal.Code(); !ok || code != DaemonHandoffCode || strings.Contains(got.Error(), "luna") {
			t.Errorf("a handoff with a subject is %q (%v), want it unwrapped with %s", got, ok, DaemonHandoffCode)
		}
	}
	// Any other error keeps the subject: a refusal its kind, code and
	// finality, a plain error its chain.
	if got, ok := core.RefusalOf(RefusalFromFailure(core.RefusalUnusablef("Settings").WithCode(code).Final(), subject)); !ok ||
		got.Kind() != core.RefusalKindUnusable || !got.IsFinal() || got.MessageIn(l10n.For("fr")) != "modèle de relecteur luna : Paramètres" {
		t.Errorf("a refusal with a subject is %+v (%v)", got, ok)
	} else if gotCode, _ := got.Code(); gotCode != code {
		t.Errorf("a refusal with a subject has code %q, want %q", gotCode, code)
	}
	cause := errors.New("disk full")
	if got := RefusalFromFailure(cause, subject); !errors.Is(got, cause) || got.Error() != "reviewer model luna: disk full" {
		t.Errorf("a plain error with a subject is %q", got)
	}
	// An oversized body is refused by a middleware before the handler runs;
	// it words the refusal for the request all the same.
	for language, want := range map[string]string{
		"":   "the request body is larger than this request accepts (8 bytes)",
		"fr": "le corps de la requête dépasse ce que cette requête accepte (8 octets)",
	} {
		headers := map[string]string{}
		if language != "" {
			headers["Accept-Language"] = language
		}
		got := request(handler, http.MethodPost, "/oversized", headers, "more than eight bytes").Body.String()
		if !strings.Contains(got, `"error":"`+want+`"`) {
			t.Errorf("%q answered %s, want %s", language, got, want)
		}
	}
	// Requests in different languages at once never take each other's.
	var wait sync.WaitGroup
	for round := range 20 {
		for _, language := range []string{"fr", "", "es", "pt-BR", "fr"} {
			wait.Add(1)
			go func() {
				defer wait.Done()
				got := body(call{"/refuse", language})
				want := map[string]string{"": "Settings", "fr": "Paramètres", "es": "Configuración", "pt-BR": "Configurações"}[language]
				if !strings.Contains(got, `"error":"`+want+`"`) {
					t.Errorf("round %d: %q answered %s, want %s", round, language, got, want)
				}
			}()
		}
	}
	wait.Wait()
}

// A failure the caller cannot correct answers 500, and when its error keeps
// its sentence in pieces (l10n.NewError) that answer is worded for the request
// as a refusal is (#2964). An error that only wraps such a sentence keeps its
// whole English chain, which says what the inner sentence does not. The
// daemon's log stays English whatever language the request asked for.
func TestInternalFailuresAreWordedInTheLanguageOfEachRequest(t *testing.T) {
	log := &lockedLog{}
	if !globalLogInIsolatedChild(t, "server::tests", "TestInternalFailuresAreWordedInTheLanguageOfEachRequest", slog.NewTextHandler(log, &slog.HandlerOptions{Level: slog.LevelWarn})) {
		return
	}
	worded := l10n.NewError("cannot read Move resource ownership: %s", errors.New("permission denied"))
	wrapped := fmt.Errorf("target builder: %w", worded)
	first := []accounts.UnavailableProfile{{ProfileID: "claude-2", Reason: l10n.Msg("%s", "quota")}}
	next := []accounts.UnavailableProfile{first[0], {ProfileID: "claude-3", Reason: l10n.Msg("%s", "signed out")}}
	handler := NewRouter().
		Route(http.MethodGet, "/worded", func(context.Context, *serverState, *http.Request) (*Response, error) { return nil, worded }).
		Route(http.MethodGet, "/wrapped", func(context.Context, *serverState, *http.Request) (*Response, error) { return nil, wrapped }).
		// The profiles reviewer selection could not check are worded with
		// the failure they are added to.
		Route(http.MethodGet, "/extended", func(ctx context.Context, _ *serverState, _ *http.Request) (*Response, error) {
			return nil, candidateRefusalFromFailure(ApiFailureFromError(ctx, worded)).withUnchecked(first).failure()
		}).
		// A second draw extends the same list in the reader's language.
		Route(http.MethodGet, "/extended-twice", func(ctx context.Context, _ *serverState, _ *http.Request) (*Response, error) {
			once := candidateRefusalFromFailure(ApiFailureFromError(ctx, worded)).withUnchecked(first)
			return nil, once.withUnchecked(next).failure()
		}).
		Layer(requestLanguage).
		Serve(&serverState{})
	const english = "cannot read Move resource ownership: permission denied"
	for _, test := range []struct{ target, language, want string }{
		{"/worded", "", english},
		{"/worded", "fr", "impossible de lire les informations de propriété des ressources du déplacement : permission denied"},
		{"/worded", "pt-BR", "não foi possível ler as informações de propriedade dos recursos da movimentação: permission denied"},
		{"/wrapped", "", "target builder: " + english},
		{"/wrapped", "fr", "target builder: " + english},
		{"/extended", "", english + ". Could not check: claude-2 (quota)."},
		{"/extended", "fr", "impossible de lire les informations de propriété des ressources du déplacement : permission denied. Impossible de vérifier : claude-2 (quota)."},
		{"/extended-twice", "fr", "impossible de lire les informations de propriété des ressources du déplacement : permission denied. Impossible de vérifier : claude-2 (quota) ; claude-3 (signed out)."},
	} {
		response := getWith(handler, test.target, map[string]string{"Accept-Language": test.language})
		if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), `"error":"`+test.want+`"`) {
			t.Errorf("%s in %q answered %d %s, want 500 with %s", test.target, test.language, response.Code, response.Body.String(), test.want)
		}
	}
	// What a caller reads about a refusal whose Message grew keeps it too.
	extended := candidateRefusalFromFailure(ApiFailureFromError(context.Background(), core.RefusalPreconditionf("Settings"))).withUnchecked(first).failure()
	if words, ok := CallerFailureWords(extended); !ok || words.In(l10n.For("fr")) != "Paramètres. Impossible de vérifier : claude-2 (quota)." {
		t.Errorf("an extended refusal reads %q (%v)", words.In(l10n.For("fr")), ok)
	}
	logged := log.String()
	if got := strings.Count(logged, "HTTP API internal error"); got != 8 {
		t.Fatalf("internal error log entries = %d, want 8: %s", got, logged)
	}
	if got := strings.Count(logged, `error="`+english+`"`) + strings.Count(logged, `error="target builder: `+english+`"`); got != 8 {
		t.Fatalf("English log entries = %d, want 8: %s", got, logged)
	}
}

// Session registration, resume, move and sub-agent placement ask shared
// helpers whether the request can run. What they refuse is the caller's to
// fix, so it answers 400 in the caller's words, not 500 (#2879). A removed
// runtime kind's notice replaces the advice to retry.
func TestSharedSessionValidationRefusalsAnswerInTheCallersWords(t *testing.T) {
	config := core.Config{Targets: map[string]core.TargetTemplate{"aws": core.TargetTemplateAwsEc2{}}}
	_, unknownProfile := config.NamedProfile("ghost")
	_, unknownTarget := config.EnsureTargetEnabled("ghost")
	_, ec2 := config.EnsureTargetEnabled("aws")
	for _, test := range []struct {
		err         error
		english     string
		french      string
		retryAdvice bool
	}{
		{unknownProfile, `unknown profile \"ghost\"; choose another profile, or add it in Settings › Profiles`, `profil \"ghost\" inconnu ; choisissez un autre profil`, true},
		{unknownTarget, `unknown runtime \"ghost\"; choose another runtime, or add it in Settings › Runtimes`, `environnement d'exécution \"ghost\" inconnu ; choisissez`, true},
		{ec2, "Per-session EC2 targets were removed.", "Les cibles EC2 par session ont été supprimées.", false},
		{core.ValidateLocalBareProjectPath("relative"), "bare project directory must be an absolute safe path", "le répertoire du projet bare doit être un chemin absolu sûr", true},
		{
			targets.ValidateResourceAllocation(core.ResourceAllocationKindContainer, core.SessionResourceAllocationAwsEc2{InstanceType: "m7i.large", Vcpus: 2, MemoryBytes: 8 << 30}),
			"this resource allocation does not match the selected runtime", "cette allocation de ressources ne correspond pas", true,
		},
		{
			targets.ValidateResourceAllocation(core.ResourceAllocationKindContainer, core.SessionResourceAllocationContainer{}),
			"a container size needs a CPU count and a memory size above zero", "la taille d'un conteneur nécessite", true,
		},
	} {
		refuse := func(context.Context, *serverState, *http.Request) (*Response, error) { return nil, test.err }
		handler := NewRouter().Route(http.MethodGet, "/refuse", refuse).Layer(requestLanguage).Serve(&serverState{})
		for language, want := range map[string]string{"": test.english, "fr": test.french} {
			response := getWith(handler, "/refuse", map[string]string{"Accept-Language": language})
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), want) {
				t.Errorf("%v in %q answered %d %s, want 400 with %s", test.err, language, response.Code, response.Body.String(), want)
			}
		}
		refusal, _ := core.RefusalOf(test.err)
		words := LifecycleFailureWords(l10n.Msg("Resume failed"), &refusal, nil, "ref").English()
		if strings.Contains(words, "retry") != test.retryAdvice {
			t.Errorf("%v publishes %q", test.err, words)
		}
	}
}

func TestUpgradeRecoveryRefusal(t *testing.T) {
	s := &ViewerSession{ID: "session-1", Lifecycle: sessionruntime.ViewerLifecycleCategoryFailed, Capabilities: ViewerSessionCapabilities{Destroy: true}}
	for d, want := range map[core.RecoveryHold]core.Refusal{
		core.RecoveryHoldCommittedUpgrade: core.CommittedContainerUpgradeRefusal(s.ID),
		core.RecoveryHoldHeldUpgrade:      core.HeldContainerUpgradeRefusal(s.ID),
	} {
		s.Verdict.ContainerUpgrade = d
		for _, got := range []*ApiFailure{promptRefusal(s), missingResumeSource(s)} {
			if got.Message != want.Error() {
				t.Errorf("%s: got %q, want %q", d, got.Message, want)
			}
		}
	}
	transition := core.SessionTransitionKindResuming
	s.Verdict.ContainerUpgrade = core.RecoveryHoldCommittedUpgrade
	s.Verdict.Transition = &transition
	for _, got := range []*ApiFailure{promptRefusal(s), missingResumeSource(s)} {
		if got.Message != core.ContainerUpgradeInProgressRefusal().Message() {
			t.Errorf("transition: %q", got.Message)
		}
	}
}

func TestFrenchRefusalAdviceUsesNamedInstance(t *testing.T) {
	t.Setenv(core.InstanceEnv, "-work")
	fr := l10n.For("fr")
	const resume = "`mj --instance=-work resume --session session-1`"
	const destroy = "`mj --instance=-work destroy --session session-1`"
	check := func(got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}

	hold, ok := core.RecoveryHoldFailedDestroy.Refusal("session-1", nil)
	if !ok {
		t.Fatal("expected failed destroy to refuse recovery")
	}
	check(hold.MessageIn(fr), "L'opération de destruction a déjà commencé. Terminez de supprimer cette session avec "+destroy+".")
	check(core.RestartRefusal("session-1", core.SessionStateError, false, true).MessageIn(fr),
		"Cette session a échoué et n'a donc aucun agent en cours d'exécution à redémarrer. Reprenez-la avec "+resume+".")
	check(core.RestartRefusal("session-1", core.SessionStateError, false, false).MessageIn(fr),
		"Cette session n'est pas en cours d'exécution et ne peut pas être reprise ; elle n'a donc aucun agent à redémarrer. Supprimez-la avec "+destroy+".")

	for _, detail := range []string{"", " Elle a échoué avec l'erreur : Paramètres"} {
		s := &ViewerSession{ID: "session-1", Lifecycle: sessionruntime.ViewerLifecycleCategoryFailed}
		if detail != "" {
			words := l10n.Msg("Settings")
			s.LaunchError, s.LaunchErrorWords = ptr(words.English()), &words
		}
		s.Capabilities.Destroy = true
		check(missingResumeSource(s).wordedIn(fr).Message,
			"cette session n'a aucun point de contrôle à partir duquel reprendre, car elle a échoué avant d'en enregistrer un. Supprimez-la avec "+destroy+"."+detail)
		check(promptRefusal(s).wordedIn(fr).Message,
			"cette session a échoué avant d'enregistrer un point de contrôle, elle ne peut donc ni recevoir de prompt ni être reprise ; supprimez-la avec "+destroy+"."+detail)

		const failed = "cette session a échoué, elle ne peut donc pas recevoir de prompt ; "
		s.HasCheckpoint, s.ResumeSource = true, true
		check(promptRefusal(s).wordedIn(fr).Message, failed+"supprimez-la avec "+destroy+"."+detail)
		s.Capabilities.Resume = true
		check(promptRefusal(s).wordedIn(fr).Message, failed+"reprenez-la avec "+resume+" ou supprimez-la avec "+destroy+"."+detail)
		s.Capabilities.Destroy = false
		check(promptRefusal(s).wordedIn(fr).Message, failed+"reprenez-la avec "+resume+"."+detail)
	}
}
