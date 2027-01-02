package handlers

import (
	"bytes"
	"cmp"
	"context"
	"hash"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"

	"github.com/thushan/olla/internal/adapter/balancer"
	"github.com/thushan/olla/internal/adapter/registry"
	"github.com/thushan/olla/internal/config"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
	"github.com/thushan/olla/internal/core/ports"
	"github.com/thushan/olla/internal/logger"
	"github.com/thushan/olla/internal/util"
)

// ModelsOnFn reports what an endpoint has loaded.
type ModelsOnFn func(endpoint *domain.Endpoint) []balancer.ModelStatus

// modelNaming is what the names that requests use stand for. The parts belong together, so
// a request reads all of them from one.
type modelNaming struct {
	resolver *registry.AliasResolver
	quality  *qualityRanking // nil without a ranking
	aliases  map[string][]string
	// generated are those of aliases that nobody has written: tasks with a config.ContextEndings.
	generated map[string]struct{}
	// fallback is the name that stands in for those that nothing here knows, or empty.
	fallback string
	// orBetter is whether a better model may answer for one that is named where no client says so.
	orBetter bool
}

type namingContextKey struct{}

// inspectionMetaNamingKey is where a request's profile has its modelNaming.
const inspectionMetaNamingKey = "model_naming"

// inspectionMetaLoadedWait is where a request's profile has the deadline for waiting on a host
// that may hold a better model but has not said what it holds.
const inspectionMetaLoadedWait = "loaded_report_wait"

// withNaming has everything that ctx is used for go by what names stand for now.
func (a *Application) withNaming(ctx context.Context) context.Context {
	return context.WithValue(ctx, namingContextKey{}, a.naming(context.Background()))
}

// naming returns what names stand for in the request of ctx, which is what it was when that
// came in, and outside of requests what they stand for now.
func (a *Application) naming(ctx context.Context) *modelNaming {
	if named, ok := ctx.Value(namingContextKey{}).(*modelNaming); ok {
		return named
	}
	if live := a.liveNaming.Load(); live != nil {
		return live
	}
	named := &modelNaming{resolver: a.aliasResolver, quality: a.quality}
	if a.Config != nil {
		named.aliases = a.Config.ModelAliases
	}
	return named
}

// newModelNaming adds the tasks of ranking to the configured aliases, so that they resolve,
// are listed and are offered to other Ollas in the same way.
func newModelNaming(cfg *config.Config, ranking *config.ModelRanking, log logger.StyledLogger) *modelNaming {
	named := &modelNaming{orBetter: cfg.TakesBetter(), aliases: make(map[string][]string, len(cfg.ModelAliases)+1), quality: newQualityRanking(ranking, cfg.Quality)}
	maps.Copy(named.aliases, cfg.ModelAliases)
	if named.quality != nil {
		for name, rule := range named.quality.rules {
			named.aliases[name] = rule.Models
		}
	}
	named.addContextEndings()
	named.setDefault(cfg.DefaultModel)
	named.addContextEndings() // of default
	named.resolver = registry.NewAliasResolverWithUnification(named.aliases, log, cfg.ModelRegistry.EnableUnifier)
	named.resolver.Derive(func(name string) (string, []string) {
		if canonical, rule := named.sized(name); rule != nil {
			return canonical, rule.Models
		}
		return "", nil
	})
	return named
}

// sized returns the rule for the name of a task, or of an alias of one, with any size after it, and
// that name as the task is written. Without a rule name means nothing of the kind.
func (n *modelNaming) sized(name string) (canonical string, rule *config.LevelRule) {
	base, tokens, ok := config.CutContextSize(name)
	if !ok || n.quality == nil || config.HasContextEnding(base) || n.meansOther(name) {
		return "", nil
	}
	alias, ok := n.resolver.ListedAliasName(base)
	if !ok || n.quality.rules[alias] == nil {
		return "", nil
	}
	return alias + name[len(base):], n.quality.rules[alias].WithContext(tokens)
}

// meansOther reports whether the ranking gives name a meaning in which a size has no part.
func (n *modelNaming) meansOther(name string) bool {
	_, ranked := n.quality.modelRank[config.QualityModelKey(name)]
	return ranked || n.quality.patternTask(name) != ""
}

// withoutSize returns the alias that alias stands for with a size, or itself if it was written so.
func (n *modelNaming) withoutSize(alias string) string {
	_, listed := n.aliases[alias]
	if _, generated := n.generated[alias]; !listed || generated {
		alias, _, _ = config.CutContextSize(alias)
	}
	return alias
}

// addContextEndings gives every task and its aliases those names for a longer context that are
// listed, unless such a name means something else already.
func (n *modelNaming) addContextEndings() {
	if n.quality == nil {
		return
	}
	taken := make(map[string]struct{}, len(n.aliases))
	for name := range n.aliases {
		taken[strings.ToLower(name)] = struct{}{}
	}
	if n.generated == nil {
		n.generated = make(map[string]struct{})
	}
	for name, rule := range maps.Clone(n.quality.rules) {
		if config.HasContextEnding(name) {
			continue
		}
		for _, size := range config.ContextEndings {
			long := name + size.Ending
			_, used := taken[strings.ToLower(long)]
			if used || n.meansOther(long) {
				continue
			}
			sized := rule.WithContext(size.Tokens)
			n.quality.rules[long], n.aliases[long] = sized, sized.Models
			n.generated[long] = struct{}{}
		}
	}
}

// yieldToModels has the generated names of named mean nothing where a host has a model that is
// called so.
func (a *Application) yieldToModels(named *modelNaming) {
	named.resolver.YieldTo(func(name string) bool { return a.onOwnHost(context.Background(), name) }, named.generated)
}

// setDefault makes target, or the task called default, what answers for unknown names, and gives
// it the name default as well.
func (n *modelNaming) setDefault(target string) {
	canonical := func(name string) (string, bool) {
		if _, ok := n.aliases[name]; ok {
			return name, true
		}
		for alias := range n.aliases {
			if strings.EqualFold(alias, name) {
				return alias, true
			}
		}
		return "", false
	}
	own, taken := canonical(config.DefaultModelName)
	if target == "" || taken {
		isTask := n.quality != nil && n.quality.rules[own] != nil
		if taken && (target != "" || isTask) {
			n.fallback = own
		}
		return
	}
	if alias, ok := canonical(target); ok {
		n.fallback = alias
		n.aliases[config.DefaultModelName] = n.aliases[alias]
		if n.quality != nil && n.quality.rules[alias] != nil {
			n.quality.rules[config.DefaultModelName] = n.quality.rules[alias]
		}
		return
	}
	if base, tokens, ok := config.CutContextSize(target); ok && n.quality != nil && !config.HasContextEnding(base) && !n.meansOther(target) {
		if alias, known := canonical(base); known && n.quality.rules[alias] != nil {
			rule := n.quality.rules[alias].WithContext(tokens)
			for _, name := range []string{target, config.DefaultModelName} {
				n.quality.rules[name], n.aliases[name] = rule, rule.Models
			}
			n.fallback, n.generated[target] = target, struct{}{}
			return
		}
	}
	n.fallback = config.DefaultModelName
	n.aliases[n.fallback] = []string{target}
	if n.quality == nil {
		return
	}
	if ranked := n.quality.ranked([]string{target}); len(ranked) > 0 {
		// Nobody asked for just this model, so a better one that is loaded will do as well.
		rule := n.quality.ranking.Rule(config.ModelTask{AtLeast: ranked[0]})
		rule.Task.Name = n.fallback
		n.quality.rules[n.fallback], n.aliases[n.fallback] = rule, rule.Models
	}
}

// renameModels puts the aliases of the configuration in force and ranking in force together, or
// the present ranking if that is nil.
func (a *Application) renameModels(ranking *config.ModelRanking) {
	a.renaming.Lock() // or one of two changes at the same time would be lost
	defer a.renaming.Unlock()
	if ranking == nil {
		ranking = a.RankingInForce()
	}
	named := newModelNaming(a.config(context.Background()), ranking, a.logger)
	a.yieldToModels(named)
	a.liveNaming.Store(named)
	if a.ownNamesFn != nil {
		a.ownNamesFn(named.useOf)
	}
}

// AliasesChanged applies the aliases of the Members in force. Requests that are already being
// handled keep those that they started with.
func (a *Application) AliasesChanged() { a.renameModels(nil) }

// useOf says what name means here, which a peer's use of it must not change.
func (n *modelNaming) useOf(name string) domain.NameUse {
	if _, isClass := config.CutQualityClass(name); isClass && n.quality != nil {
		return domain.NameDefined // levels are always those of the ranking here
	}
	if n.resolver != nil && n.resolver.IsAlias(name) {
		if slices.ContainsFunc(n.resolver.GetActualModels(name), func(m string) bool { return strings.EqualFold(m, name) }) {
			return domain.NameListed
		}
		return domain.NameDefined
	}
	if n.quality == nil {
		return domain.NameUnused
	}
	if _, ranked := n.quality.modelRank[config.QualityModelKey(name)]; ranked {
		return domain.NameRanked
	}
	if n.quality.patternTask(name) != "" {
		return domain.NamePattern
	}
	return domain.NameUnused
}

// levelRuleFor returns what may answer for a name that stands for "this model or a better
// one", or nil when it means exactly what it says.
func (n *modelNaming) levelRuleFor(name string) *config.LevelRule {
	if n.quality == nil {
		return nil
	}
	if n.resolver != nil {
		if alias, ok := n.resolver.CanonicalAliasName(name); ok {
			if _, listed := n.aliases[alias]; listed {
				return n.quality.rules[alias]
			}
			_, rule := n.sized(name)
			return rule
		}
	}
	return nil
}

// betterRuleFor returns what may answer for a ranked model that is named itself, where it has no
// place and cannot be loaded, or nil if nothing may.
func (n *modelNaming) betterRuleFor(ctx context.Context, name string) *config.LevelRule {
	// Another Olla has settled which model it is to be, by what its own client may have.
	if n.quality == nil || domain.IsViaOlla(ctx) || n.resolver != nil && n.resolver.IsAlias(name) {
		return nil
	}
	takes := n.orBetter
	if client := domain.ClientFrom(ctx); client != nil {
		takes = client.OrBetter
	}
	if !takes {
		return nil
	}
	named := n.quality.ranked([]string{name})
	if len(named) == 0 {
		return nil
	}
	return n.quality.ranking.Rule(config.ModelTask{AtLeast: named[0]})
}

// resolveNamed is for a request that names a ranked model. exact is what there is for that name
// alone, which comes first and is all there is if nothing better may answer.
func (a *Application) resolveNamed(ctx context.Context, profile *domain.RequestProfile, floor *qualityFloor, candidates []*domain.Endpoint, exact func() []*domain.Endpoint) []*domain.Endpoint {
	dropModelChoice(profile) // of an earlier try, when other hosts were up
	endpoints, rule := exact(), floor.rule
	room := contextRoom{needs: floor.needs, listed: floor.ranking.ranking.Lacking}
	named := rule.Models[0]
	models := registry.ModelCandidates(ctx, []string{named}, a.modelRegistry, a.logger)
	if len(models) == 0 || slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool { return models[e.URLString] == nil }) {
		return endpoints // nobody knows the name, or the routing strategy has something else in mind
	}
	better := a.candidatesWithRoom(ctx, candidates, a.modelsWithRoom(ctx, slices.Clone(rule.Models[1:]), &room), &room)
	up := slices.ContainsFunc(endpoints, func(e *domain.Endpoint) bool { return e.Status.IsRoutable() })
	if !up {
		a.awaitLoadedReports(ctx, profile, candidates, better)
	}
	levels := &domain.ModelLevels{Level: make(map[string]int, len(rule.Models)), Floor: floor.rank}
	for _, model := range rule.Models[1:] {
		levels.Level[model] = rule.Level[model] + 1 // its equals, too, are not what was asked for
	}
	choices := make(map[string][]string, len(candidates))
	var usable []*domain.Endpoint
	for _, endpoint := range candidates {
		url := endpoint.URLString
		var can []string
		if up && slices.Contains(endpoints, endpoint) {
			can = append(can, named)
		}
		if up {
			can = append(can, better[url]...)
		} else {
			// The host with the model is down. To wait for a better one to be loaded, which
			// this request does not cause, could take forever.
			can = append(can, a.loadedOf(endpoint, better[url])...)
		}
		if len(can) > 0 {
			choices[url], usable = can, append(usable, endpoint)
		}
	}
	if len(usable) == 0 || up && len(usable) == len(endpoints) && !anyOther(choices, named) {
		return endpoints
	}
	if up {
		levels.Named = named
	} else {
		profile.RoutingDecision = ports.NewRoutingDecision(qualityStrategy, ports.RoutingActionRouted, "quality_floor_met")
	}
	storeModelChoice(profile, domain.NewModelChoice(choices, nil).WithLevels(levels).Avoid(alwaysThinking(usable, choices, floor.noThinking)))
	return usable
}

func anyOther(choices map[string][]string, named string) bool {
	for _, models := range choices {
		if slices.ContainsFunc(models, func(m string) bool { return m != named }) {
			return true
		}
	}
	return false
}

// loadedOf returns those of models that endpoint says it has loaded.
func (a *Application) loadedOf(endpoint *domain.Endpoint, models []string) []string {
	if a.modelsOnFn == nil || len(models) == 0 || !endpoint.Status.IsRoutable() {
		return nil
	}
	loaded := a.modelsOnFn(endpoint)
	return slices.DeleteFunc(slices.Clone(models), func(model string) bool {
		return !slices.ContainsFunc(loaded, func(s balancer.ModelStatus) bool { return strings.EqualFold(s.Model, model) })
	})
}

// awaitLoadedReports waits, as at the start for a host that has not been asked, for a host that
// may hold a better model but has not said what it holds yet. The host with the named model is
// down, and one that has just come back has not been asked what it holds, so its better model may
// be loaded and free. Unlike waiting for a load, which this request does not cause and could take
// forever, the host answers what it holds within a poll or two. A request waits once, and no
// longer than firstLookWait.
func (a *Application) awaitLoadedReports(ctx context.Context, profile *domain.RequestProfile, candidates []*domain.Endpoint, better map[string][]string) {
	if a.modelsOnFn == nil {
		return
	}
	silent := func() bool {
		return slices.ContainsFunc(candidates, func(e *domain.Endpoint) bool {
			return !e.Peer && e.Status.IsRoutable() && e.ReportsLoaded() && len(better[e.URLString]) > 0 && a.modelsOnFn(e) == nil
		})
	}
	if !silent() {
		return
	}
	deadline, ok := profile.InspectionMeta.Load(inspectionMetaLoadedWait)
	if !ok {
		deadline = time.Now().Add(firstLookWait)
		profile.SetInspectionMeta(inspectionMetaLoadedWait, deadline)
	}
	until, _ := deadline.(time.Time)
	for ctx.Err() == nil && time.Now().Before(until) && silent() {
		time.Sleep(firstLookPoll)
	}
}

// taskOf returns the task that a request is for, or nil. Another Olla has settled the model
// and the fields already, so what is left of its task is where this one prefers to run it.
func (a *Application) taskOf(r *http.Request, pr *proxyRequest) *domain.RequestTask {
	if floor := qualityFloorOf(pr.profile); floor != nil && floor.rule != nil && !floor.named {
		return floor.rule.Task
	}
	rule := a.linkedRule(r)
	if rule == nil {
		return nil
	}
	return &domain.RequestTask{Name: rule.Task.Name, PreferHosts: rule.Task.PreferHosts}
}

// linkedRule returns what may answer here for the task that another Olla's client has asked for, or
// nil if that named a model. Nobody has named one for a task that only the other one knows, so
// any ranked model counts as good enough for that.
func (a *Application) linkedRule(r *http.Request) *config.LevelRule {
	name := r.Header.Get(constants.HeaderXOllaTask)
	named := a.naming(r.Context())
	if name == "" || !domain.IsViaOlla(r.Context()) || named.quality == nil || named.resolver == nil || len(named.quality.tiers) == 0 {
		return nil
	}
	if rule := named.levelRuleFor(name); rule != nil {
		return rule
	}
	worst := named.quality.tiers[len(named.quality.tiers)-1]
	return named.quality.ranking.Rule(config.ModelTask{AtLeast: worst.Models[0]})
}

// enoughHere returns which models of each endpoint would do for such a request, by the same steps
// as for one of a client of our own.
func (a *Application) enoughHere(ctx context.Context, r *http.Request, rule *config.LevelRule, log logger.StyledLogger) *domain.ModelChoice {
	quality := a.naming(ctx).quality
	profile := domain.NewRequestProfile(r.URL.Path)
	profile.ModelName = cmp.Or(rule.Task.Name, config.DefaultModelName)
	floor := &qualityFloor{ranking: quality, rule: rule, rank: quality.worstRank(rule.Models), needs: a.needsOf(r, quality.ranking.Lacks)}
	as := &proxyRequest{profile: profile, model: profile.ModelName, requestLogger: log}
	choose := a.withNeededContext(ctx, as, func(ctx context.Context) ([]*domain.Endpoint, error) {
		endpoints, err := a.discoveryService.GetHealthyEndpoints(ctx)
		if err != nil {
			return nil, err
		}
		return a.resolveLevelEndpoints(ctx, profile, floor, usableEndpoints(ctx, endpoints), log), nil
	})
	endpoints, err := choose(domain.WithUnavailableEndpoints(ctx))
	choice := as.modelChoice()
	if err != nil || choice == nil {
		return domain.NewModelChoice(nil, nil)
	}
	choice.LimitTo(endpoints)
	return choice
}

// needsOf reads what a request needs of a model beyond text, of the things that some models
// are listed as lacking, or that a host says one lacks.
func (a *Application) needsOf(r *http.Request, lacks map[string][]string) []string {
	matters := func(need string) bool {
		return len(lacks[need]) > 0 || a.anyHost(r.Context(), func(said *domain.Availability) bool { return said.AnyWithout(need) })
	}
	tools, vision := matters(config.NeedTools), matters(config.NeedVision)
	if !tools && !vision {
		return nil
	}
	body := a.bufferBody(r)
	var needs []string
	if tools && gjson.GetBytes(body, "tools.#").Int() > 0 {
		needs = append(needs, config.NeedTools)
	}
	if vision && hasImage(body) {
		needs = append(needs, config.NeedVision)
	}
	return needs
}

// hasImage looks through the messages of any API, tool results included.
func hasImage(body []byte) bool {
	if !bytes.Contains(body, []byte("image")) {
		return false
	}
	found := false
	var look func(value gjson.Result, level int) bool
	look = func(value gjson.Result, level int) bool {
		if value.IsObject() {
			switch value.Get("type").String() {
			case "image", "image_url", "input_image":
				found = true
			}
			// Ollama's own API lists them beside the text.
			found = found || value.Get("images.#").Int() > 0
		}
		switch {
		case found || (!value.IsObject() && !value.IsArray()):
		case level >= util.MaxJSONWalk:
			found = mentionsImage(value.Raw)
		default:
			value.ForEach(func(_, item gjson.Result) bool { return look(item, level+1) })
		}
		return !found
	}
	for _, messages := range gjson.GetManyBytes(body, "messages", "input", "images") {
		if messages.IsArray() {
			look(messages, 0)
		}
	}
	return found || gjson.GetBytes(body, "images.#").Int() > 0
}

// mentionsImage stands in for hasImage where that no longer looks, and rather says yes: a model
// that sees also answers text, but one that does not fails with an image or ignores it.
func mentionsImage(raw string) bool {
	return slices.ContainsFunc([]string{`"image"`, `"image_url"`, `"input_image"`, `"images"`}, func(name string) bool {
		return strings.Contains(raw, name)
	})
}

// resolveLevelEndpoints narrows candidates to those with a model that is good enough. Which
// of them answers, and where, is left to the balancer.
func (a *Application) resolveLevelEndpoints(ctx context.Context, profile *domain.RequestProfile, floor *qualityFloor, candidates []*domain.Endpoint, log logger.StyledLogger) []*domain.Endpoint {
	quality, rule, needs := floor.ranking, floor.rule, append(slices.Clone(floor.rule.Requires), floor.needs...)
	room := contextRoom{tokens: rule.Context, needs: needs, listed: quality.ranking.Lacking}
	fit := func(models []string) []string {
		return a.modelsWithRoom(ctx, slices.Clone(models), &room)
	}
	route := func(models []string, levels *domain.ModelLevels, action, reason string) []*domain.Endpoint {
		if len(models) == 0 {
			return nil
		}
		endpointModels := a.candidatesWithRoom(ctx, candidates, models, &room)
		endpoints := endpointsWithModels(candidates, endpointModels)
		if len(endpoints) == 0 {
			return nil
		}
		var degraded map[string]string
		if action == ports.RoutingActionFallback {
			degraded = make(map[string]string, len(models))
			for _, model := range models {
				degraded[model] = "min=" + quality.tiers[floor.rank].Name + " got=" + quality.tierOf(model)
			}
		}
		storeModelChoice(profile, domain.NewModelChoice(endpointModels, degraded).WithLevels(levels).
			Avoid(alwaysThinking(endpoints, endpointModels, floor.noThinking)))
		profile.RoutingDecision = ports.NewRoutingDecision(qualityStrategy, action, reason)
		log.Debug("Model level resolved", "name", profile.ModelName, "models", models, "action", action, "matched_endpoints", len(endpoints))
		return endpoints
	}

	good := slices.DeleteFunc(fit(rule.Models), func(m string) bool { return quality.modelRank[config.QualityModelKey(m)] > floor.rank })
	levels := &domain.ModelLevels{Level: rule.Level, Floor: floor.rank, PreferBest: rule.PreferBest, SwapProtect: rule.SwapProtect}
	if len(good) > 0 {
		// Where nothing on the named level can do what the request needs, the nearest level
		// that can takes its place.
		levels.Loadable = rule.Level[good[0]]
	}
	if rule.LoadBetter {
		levels.Loadable = len(rule.Models)
	}
	if a.mayKeep(ctx, floor, needs) && !slices.Contains(good, floor.kept) {
		// The ranking has changed under a conversation, which goes on as it was.
		levels.Level = maps.Clone(levels.Level)
		levels.Level[floor.kept] = 0
		good = append(good, floor.kept)
	}
	if endpoints := route(good, levels, ports.RoutingActionRouted, "quality_floor_met"); endpoints != nil {
		return endpoints
	}
	for _, below := range rule.Below {
		below = fit(below)
		levels := &domain.ModelLevels{Level: map[string]int{}, Floor: floor.rank, SwapProtect: rule.SwapProtect}
		if endpoints := route(below, levels, ports.RoutingActionFallback, "quality_degraded"); endpoints != nil {
			return endpoints
		}
	}
	profile.RoutingDecision = ports.NewRoutingDecision(qualityStrategy, ports.RoutingActionRejected, qualityCodeUnavailable)
	if room.tooSmall && !room.enough {
		// Waiting would not help, so the client is not told to come back.
		profile.RoutingDecision.Reason = qualityCodeNoContext
		profile.RoutingDecision.StatusCode = http.StatusNotFound
		profile.RoutingDecision.LargestContext = room.largest
	}
	return []*domain.Endpoint{}
}

// contextRoom is what a request needs of a host for its model, and what looking for one with
// enough context has found.
type contextRoom struct {
	// listed reports whether the ranking says that model lacks any of needs.
	listed   func(model string, needs []string) bool
	needs    []string
	tokens   int64 // 0 is any
	enough   bool  // one has it, or may have it once it is back
	tooSmall bool  // one has the model, but not the context
	largest  int64 // the most that such a one has
}

// anything reports whether every host with the model will do.
func (r *contextRoom) anything() bool { return r.tokens <= 0 && len(r.needs) == 0 }

// modelsWithRoom leaves out the models that no host can give so much context, or that can do
// what is needed on none, whether it takes requests at the moment or not. One that may still say how
// much it has counts as able.
func (a *Application) modelsWithRoom(ctx context.Context, models []string, room *contextRoom) []string {
	if room.anything() {
		return models
	}
	lacking := func(model string) bool { return room.listed != nil && room.listed(model, room.needs) }
	if a.repository == nil {
		return slices.DeleteFunc(models, lacking)
	}
	endpoints, err := a.repository.GetHealthy(domain.WithUnavailableEndpoints(ctx))
	if err != nil {
		return slices.DeleteFunc(models, lacking)
	}
	candidates := registry.ModelCandidates(ctx, models, a.modelRegistry, a.logger)
	return slices.DeleteFunc(models, func(model string) bool {
		has, unable := false, false
		for _, endpoint := range usableEndpoints(ctx, endpoints) {
			if !slices.Contains(candidates[endpoint.URLString], model) {
				continue
			}
			if room.lacks(endpoint, model) {
				unable = true
				continue
			}
			size := endpoint.ReliableContext(model)
			if size >= room.tokens || (size == 0 && mayStillSay(endpoint)) {
				has, room.enough = true, true
			} else {
				room.tooSmall, room.largest = true, max(room.largest, size)
			}
		}
		return !has && (unable || room.tokens > 0 || lacking(model))
	})
}

// mayStillSay reports whether endpoint is silent about its models only for now.
func mayStillSay(endpoint *domain.Endpoint) bool {
	return endpoint.Status != domain.StatusHealthy || endpoint.Availability.Paused() != "" ||
		(endpoint.ReportsLoaded() && !endpoint.Availability.Reported())
}

// candidatesWithRoom is registry.ModelCandidates for those of endpoints that have what the
// request needs for the model.
func (a *Application) candidatesWithRoom(ctx context.Context, endpoints []*domain.Endpoint, models []string, room *contextRoom) map[string][]string {
	candidates := registry.ModelCandidates(ctx, models, a.modelRegistry, a.logger)
	if room.anything() {
		return candidates
	}
	able := make(map[string][]string, len(candidates))
	for _, endpoint := range endpoints {
		fitting := slices.DeleteFunc(slices.Clone(candidates[endpoint.URLString]), func(model string) bool {
			return room.lacks(endpoint, model) || (room.tokens > 0 && endpoint.ReliableContext(model) < room.tokens)
		})
		if len(fitting) > 0 {
			able[endpoint.URLString] = fitting
		}
	}
	return able
}

// contextOf is the context that a name asks for, or 0 if it is not a task with one.
func (n *modelNaming) contextOf(name string) int64 {
	if n.quality == nil || n.quality.rules[name] == nil {
		return 0
	}
	return n.quality.rules[name].Context
}

// mayKeep reports whether the model that a conversation has had may go on answering it. It
// may not when this turn asks for more than the model can do or is.
func (a *Application) mayKeep(ctx context.Context, floor *qualityFloor, needs []string) bool {
	if floor.kept == "" || len(a.modelsWithRoom(ctx, []string{floor.kept}, &contextRoom{needs: needs, listed: floor.ranking.ranking.Lacking})) == 0 {
		return false
	}
	rank, ranked := floor.ranking.modelRank[config.QualityModelKey(floor.kept)]
	if !ranked {
		rank = len(floor.ranking.tiers)
	}
	return rank <= floor.asked
}

// worstRank is the tier that a rule asks for at least.
func (q *qualityRanking) worstRank(models []string) int {
	worst := 0
	for _, model := range models {
		worst = max(worst, q.modelRank[config.QualityModelKey(model)])
	}
	return worst
}

// loadedModelStatus returns nothing for a client: when others last used a model is not its
// business.
func (a *Application) loadedModelStatus(ctx context.Context, endpoint *domain.Endpoint) []domain.LoadedModelStatus {
	if domain.ClientFrom(ctx) != nil {
		return nil
	}
	return a.modelsLoadedOn(endpoint)
}

// modelsLoadedOn returns nil for an endpoint that does not report them.
func (a *Application) modelsLoadedOn(endpoint *domain.Endpoint) []domain.LoadedModelStatus {
	if a.modelsOnFn == nil {
		return nil
	}
	quality, models := a.naming(context.Background()).quality, a.modelsOnFn(endpoint)
	if models == nil {
		return nil
	}
	loaded := make([]domain.LoadedModelStatus, 0, len(models))
	for _, model := range models {
		status := domain.LoadedModelStatus{
			Model: model.Model, LoadedSince: model.LoadedSince, LastNeeded: model.LastNeeded,
			InUse: model.InUse, Downgradable: model.Downgradable, GoesBackAt: model.GoesBackAt, GoesBackTo: model.GoesBackTo, Quant: endpoint.Availability.Quant(model.Model),
		}
		if model.Ranked && quality != nil {
			status.Tier = quality.tierOf(model.Model)
		}
		loaded = append(loaded, status)
	}
	return loaded
}

// hashLoadedModels skips the time of the last need, which changes with every request.
func hashLoadedModels(h hash.Hash, loaded []domain.LoadedModelStatus) {
	hashEtagString(h, strconv.FormatBool(loaded == nil))
	minute := func(at *time.Time) string {
		if at == nil {
			return ""
		}
		return at.Format("15:04") // as the page shows it
	}
	for i := range loaded {
		model := &loaded[i]
		hashEtagString(h, model.Model)
		hashEtagString(h, model.Tier)
		hashEtagString(h, model.Quant)
		hashEtagString(h, model.GoesBackTo+minute(model.GoesBackAt))
		hashEtagString(h, strconv.FormatBool(model.InUse)+strconv.FormatBool(model.Downgradable))
	}
}
