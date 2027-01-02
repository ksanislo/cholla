// API contracts for the three status surfaces, hand-mirrored from the Go
// handler response structs. Types only, no runtime code. Keep this in
// lockstep with:
//   - internal/app/handlers/handler_status.go
//   - internal/app/handlers/handler_status_endpoints.go
//   - internal/app/handlers/handler_status_models.go
//
// Discipline: time.Time serialises via encoding/json as an ISO 8601 string,
// so every time.Time becomes string here. Pointer fields and omitempty
// fields become optional; plain fields with no omitempty stay required.

// Poll lifecycle state shared by every store. Lifted here so the stores can
// pin PollStore<StatusResponse> etc. against a single source of truth.
export type PollStatus = 'loading' | 'ok' | 'error' | 'stale';

// --- handler_status.go -------------------------------------------------

export interface SecurityViolation {
  rate_limits: number;
  size_limits: number;
}

export interface SecuritySummary {
  status: string;
  blocked_ips: number;
  violations: SecurityViolation;
}

export interface ProxySummary {
  engine: string;
  profile: string;
  balancer: string;
}

export interface SystemSummary {
  start_time: string;
  status: string;
  endpoints_up: string;
  success_rate: string;
  avg_latency: string;
  total_traffic: string;
  uptime: string;
  version: string;
  commit: string;
  // The program this one is a fork of, with its version. Absent on older builds.
  based_on?: string;
  active_connections: number;
  security_violations: number;
  total_requests: number;
  total_failures: number;
  // Lets the dashboard branch on the no-traffic state without guessing from
  // a "0%" success rate. Always emitted by the backend (no omitempty); false
  // on a fresh boot, flips true once any proxy request has been counted.
  // When false, success_rate arrives as "N/A" rather than "0%".
  has_traffic: boolean;
}

export interface EndpointModelsResponse {
  last_updated: string;
  count: number;
}

export interface EndpointResponse {
  avg_latency_ms?: number;
  next_check_at?: string;
  health_check_at?: string;
  models: EndpointModelsResponse;
  name: string;
  status: string;
  success_rate: string;
  avg_latency: string;
  traffic: string;
  last_check: string;
  next_check: string;
  issues: string;
  url: string;
  id: string;
  priority: number;
  connections: number;
  requests: number;
  min_latency_ms: number;
  max_latency_ms: number;
}

export interface StatusResponse {
  timestamp: string;
  proxy: ProxySummary;
  endpoints: EndpointResponse[];
  security: SecuritySummary;
  system: SystemSummary;
}

// --- handler_status_endpoints.go --------------------------------------

export interface EndpointSummary {
  // The day on which it last listed its models, if it has not since the start.
  models_from?: string;
  avg_latency_ms?: number;
  next_check_at?: string;
  health_check_at?: string;
  last_model_sync_at?: string;
  name: string;
  type: string;
  status: string;
  last_model_sync?: string;
  health_check: string;
  response_time?: string;
  success_rate: string;
  issues?: string;
  url: string;
  id: string;
  // Where this visitor finds the host's own page, below this address.
  page?: string;
  priority: number;
  model_count: number;
  request_count: number;
  min_latency_ms: number;
  max_latency_ms: number;
  active_connections: number;
  // "held" by a hold of this Cholla, or what the backend says it is doing, such as "loading".
  // For a host behind a linked gateway "held" is a hold of that one.
  paused?: string;
  // What the backend says it is doing while it is held.
  host_paused?: string;
  coming_model?: string;
  holds?: HoldStatus[];
  // Absent when the endpoint does not report them, [] when none is loaded.
  loaded_models?: LoadedModel[];
  // What a request could make the endpoint load, without the loaded ones.
  installed_models?: InstalledModel[];
  host?: HostReport;
  // The setting: how full the others are before this one gets new chats.
  join_at_percent?: number;
  // When this endpoint gets new chats by its class rather than by a priority and a mark:
  // all-first, front-loaded, normal, rear-loaded or all-last. Every endpoint has one.
  load_class?: LoadClass;
  // Set for a linked gateway.
  peer?: boolean;
  // For such a one: the hosts behind it, if it shows them.
  hosts?: PeerHost[];
  // What the endpoint did over the last few minutes, for the overview. Absent when nothing is
  // known, and for a linked gateway, whose hosts carry their own.
  recent?: RecentPerf;
}

/** When an endpoint gets new chats, in place of a priority and a mark. */
export type LoadClass = 'all-first' | 'front-loaded' | 'normal' | 'rear-loaded' | 'all-last';

// What one endpoint did over the last few minutes. A rate that nothing was measured for is
// absent or null, because 0 would say "not measured" is a speed of zero, which it is not.
export interface RecentPerf {
  // The seconds the rates cover: the whole window, or the time since the start where less.
  window_s: number;
  // Requests that ended with an answer in the window, of every client.
  turns: number;
  turns_per_min: number;
  read_tps?: number;
  write_tps?: number;
  // What the endpoint wrote in all per second over the window, running answers included.
  total_write_tps?: number;
  // The last known speeds, howsoever old, for a window with nothing in it.
  last?: RecentLast;
}

export interface RecentLast {
  read_tps?: number | null;
  write_tps?: number | null;
  at: string;
}

// A host behind a linked gateway. Its name is only unique there.
export interface PeerHost
  extends Pick<EndpointSummary, 'id' | 'name' | 'type' | 'status' | 'paused' | 'coming_model' | 'loaded_models' | 'installed_models' | 'host' | 'recent'> {
  places?: Partial<EndpointLoad>;
  // What this Cholla may use of the host, as the gateway there says. Absent when it has none to
  // tell, such as an older one, so the places of everybody are all there is.
  share?: PeerHostShare;
}

// What may be used of a host behind a linked gateway from here.
export interface PeerHostShare {
  // How many requests may run there at most from here.
  places: number;
  // How many of those are taken, by this Cholla and by others.
  in_use: number;
}

export interface LoadError {
  at?: string;
  code?: string;
  message?: string;
}

// What the backend says about itself and its machine. Sizes are in bytes.
export interface HostReport {
  // What runs there, "Cholla" for a linked gateway, and its version.
  program?: string;
  version?: string;
  // Set for a linked gateway from another release than this one.
  version_differs?: boolean;
  started_at?: string;
  error?: LoadError;
  load?: { since?: string; eta_s?: number; share?: number };
  blocked?: { since?: string; reason?: string };
  hardware?: { cards?: HostGpu[]; ram_total?: number; ram_available?: number };
  priority_range?: number[];
}
export interface HostGpu {
  name?: string;
  vram_total?: number;
  vram_used?: number;
  vram_other?: number;
}

// What a backend says about running a model, beyond its places.
export interface ModelAbilities {
  video?: boolean;
  tools?: boolean;
  thinking?: string;
  thinking_levels?: string[];
  read_tps?: number;
  write_tps?: number;
  error?: LoadError;
}

// What the backend does not say is left out.
export interface InstalledModel extends ModelAbilities {
  model: string;
  quant?: string;
  images?: boolean;
  context?: number;
  slots?: number;
  load_s?: number;
  load_failed?: boolean;
}

// One hold on an endpoint. note and path come from the operator's own files.
export interface HoldStatus {
  since?: string;
  age?: string;
  path?: string;
  note?: string;
}

export interface LoadedModel {
  loaded_since?: string;
  last_needed?: string;
  /** When goes_back_to takes its place, unless something needs it by then. */
  goes_back_at?: string;
  goes_back_to?: string;
  model: string;
  tier?: string;
  in_use: boolean;
  downgradable: boolean;
}

// Absent without a ranking file.
export interface ModelRanking {
  loaded_at: string;
  tasks?: Record<string, string>;
  // Tokens a task asks for, only for tasks that name a size.
  task_contexts?: Record<string, number>;
  file: string;
  error?: string;
  ranking: string[][];
  missing_models?: string[];
  shadowed_models?: string[];
}

/** How the gateway's config file is doing. Absent for a client and without a file. */
export interface ConfigStatus {
  loaded_at: string;
  file: string;
  /** Why the file as it is now is not used. */
  error?: string;
  /** Settings changed in the file that only a restart applies. */
  needs_restart?: string[];
}

/** What becomes of chats whose model name nothing here knows. Absent for a client. */
export interface UnknownNames {
  answered_by?: string;
  unavailable?: boolean;
}

export interface EndpointStatusResponse {
  unknown_names?: UnknownNames;
  model_ranking?: ModelRanking;
  config?: ConfigStatus;
  timestamp: string;
  endpoints: EndpointSummary[];
  total_count: number;
  healthy_count: number;
  routable_count: number;
}

// --- handler_status_models.go ----------------------------------------

export interface ModelSummary {
  last_seen_at?: string;
  name: string;
  type?: string;
  family?: string;
  size?: string;
  params?: string;
  quant?: string;
  last_seen: string;
  endpoints: string[];
  // Positional pair of `endpoints`: endpoints[i] is hosted on endpoint_ids[i].
  // The backend emits both omitempty, so either may be absent on older builds;
  // when present the ids are the keys to EndpointsPanel's ep-${stableId(id)}
  // row ids (display names are NOT unique - see EndpointsPanel.dup-names.test).
  endpoint_ids?: string[];
  aliases?: string[];
  capabilities?: string[];
  // Below: absent on older builds, and for a client's key.
  images?: boolean;
  active_params?: string;
  // Fields read from the model's name, because no host gave them.
  guessed?: string[];
  tasks?: string[];
  hosts?: ModelHost[];
  // Place in the ranking, 1 for the best.
  level?: number;
}

// What one endpoint says about a model. id matches endpoint_ids.
export interface ModelHost extends ModelAbilities {
  name: string;
  id: string;
  state?: 'loaded' | 'installed' | 'loading' | 'offline';
  paused?: string;
  quant?: string;
  context?: number;
  slots?: number;
  images?: boolean;
  load_s?: number;
  load_failed?: boolean;
}

export interface ModelGroupSummary {
  family: string;
  models: ModelSummary[];
  endpoints: string[];
  model_count: number;
}

// Every model against every host, with catalogue=true.
export interface ModelCatalogue {
  hosts: CatalogueHost[];
  models: CatalogueModel[];
}

export interface CatalogueHost {
  name: string;
  id: string;
  status: string;
  paused?: string;
  // Set by shownHosts: the linked gateway whose hold it is, if it is not one of this Cholla.
  paused_by?: string;
  // What its list of models covers: absent if it has not sent any.
  lists?: 'installed' | 'loaded' | 'offered';
  // The day of that list, if the host has sent none since the start.
  models_from?: string;
  // Names. Absent when no keys are needed, and for a client's key.
  clients?: string[];
  // These are all clients that there are.
  all_clients?: boolean;
  model_filter?: { include?: string[]; exclude?: string[] };
  peer?: boolean;
  // For a host behind a linked gateway: that one's name and id.
  via?: string;
  via_id?: string;
  only_when_loaded?: boolean;
}

export interface CatalogueModel extends ModelSummary {
  // One for each host, in the same order.
  marks: ModelMark[];
}

export interface ModelMark {
  state: 'loaded' | 'installed' | 'loading' | 'offline' | 'available' | 'absent' | 'unknown';
  free?: number;
  kept_away?: 'model_filter' | 'own_name' | 'only_when_loaded' | 'load_failed';
  rule?: string;
}

export interface ModelStatusResponse {
  catalogue?: ModelCatalogue;
  timestamp: string;
  models_by_family: Record<string, string[]>;
  recent_models: ModelSummary[];
  model_groups?: ModelGroupSummary[];
  total_models: number;
  total_families: number;
  total_endpoints: number;
}

// /internal/stats/sticky. When sticky sessions are off the handler answers
// 200 {"enabled":false} and nothing else, so every other field is optional.
// Counters are raw numbers.
export interface StickyStatsResponse {
  enabled: boolean;
  active_sessions?: number;
  insertions?: number;
  hits?: number;
  misses?: number;
  evictions?: number;
  max_sessions?: number;
  idle_ttl_seconds?: number;
}

// /internal/stats/translators. Counts are numbers; rates, success and latency
// arrive as pre-formatted strings ("42.5%", "1.2s").
export interface TranslatorStatsEntry {
  translator_name: string;
  success_rate: string;
  passthrough_rate: string;
  average_latency: string;
  total_requests: number;
  successful_requests: number;
  failed_requests: number;
  passthrough_requests: number;
  translation_requests: number;
  streaming_requests: number;
  non_streaming_requests: number;
  fallback_no_compatible_endpoints: number;
  fallback_translator_does_not_support_passthrough: number;
  fallback_cannot_passthrough: number;
}

export interface TranslatorStatsResponse {
  timestamp: string;
  translators: TranslatorStatsEntry[];
  // The dashboard derives its own totals, so the parser does not populate this.
  summary?: {
    overall_success_rate: string;
    overall_passthrough_rate: string;
    total_translators: number;
    active_translators: number;
    total_requests: number;
    total_passthrough: number;
    total_translations: number;
    total_streaming: number;
    total_non_streaming: number;
  };
}

// /internal/process. Memory sizes, durations and the pressure/health labels are
// pre-formatted strings; goroutine count and GC cycles are numbers. avg_gc_pause
// is "" until the first GC has run.
export interface ProcessStatsResponse {
  timestamp: string;
  memory: {
    heap_alloc: string;
    heap_sys: string;
    heap_inuse: string;
    memory_pressure: string;
  };
  garbage_collection: {
    avg_gc_pause: string;
    num_gc_cycles: number;
  };
  goroutines: { health_status: string; count: number };
  runtime: { uptime: string; go_version: string; num_cpu: number };
}

// /internal/stats/queue. Clients is empty until something has run; its name is
// "" when no client keys are configured.
export interface ClientLoad {
  endpoints: { name: string; running: number; max_concurrent: number }[];
  name: string;
  running: number;
  waiting: number;
  max_concurrent: number;
  longest_wait_ms: number;
  refused: number;
  given_up: number;
}

export interface EndpointLoad {
  name: string;
  // running counts Olla's own requests, others the ones it was not asked for.
  running: number;
  others: number;
  max_active: number;
  reserved_slots: number;
}

export interface QueueStats {
  enabled: boolean;
  max_wait: string;
  waiting: number;
  longest_wait_ms: number;
  // Requests that never started, counted from since, which older versions leave out.
  since: string;
  refused: number;
  given_up: number;
  clients: ClientLoad[];
  endpoints: EndpointLoad[];
}

// /internal/stats/requests. A number that is not known is undefined, never 0.
export interface Spread {
  mean: number;
  median: number;
  p90: number;
  samples: number;
}

export interface LiveRequest {
  id: string;
  started: string;
  state: string;
  // Set while only recent chats with another model on a host keep it waiting.
  waits_for?: { host: string; model: string; until: string };
  model: string;
  host: string;
  // The machine that answered, when a linked gateway says which of its machines it was. Empty
  // until its answer says so, and then host stands for it.
  behind: string;
  client: string;
  task: string;
  attempts: number;
  total_s: number;
  wait_s?: number;
  write_tps?: number;
  prompt_tokens?: number;
  cached_tokens?: number;
  output_tokens?: number;
}

export interface EndedRequest extends Omit<LiveRequest, 'state' | 'waits_for'> {
  ended: string;
  end: string;
  read_s?: number;
  write_s?: number;
  paused_s?: number;
  thinking_tokens?: number;
  // read_s is only an upper limit, because the host did not report it.
  read_may_wait: boolean;
  // The same for write_s, which may include pauses.
  write_may_pause: boolean;
}

export interface RequestMeasures {
  count: number;
  ends: Record<string, number>;
  turn_s?: Spread;
  wait_s?: Spread;
  output_tokens?: Spread;
  uncached_tokens?: Spread;
  read_tps?: number;
  write_tps?: number;
}

// A model on a host, or a task.
export interface RequestSummary extends RequestMeasures {
  model: string;
  host: string;
  // The machine that answered, when a linked gateway says which of its machines it was.
  behind: string;
  task: string;
  classes: (RequestMeasures & { class: string })[];
  turns_per_chat?: Spread;
  chat_s?: Spread;
  estimate?: { seconds?: number; samples: number };
}

export interface RequestStats {
  since: string;
  kept: number;
  limit: number;
  live: LiveRequest[];
  models: RequestSummary[];
  tasks: RequestSummary[];
  recent: EndedRequest[];
}

// /internal/ui/settings.json, from the dashboard section of the config.
export interface SiteLink {
  name: string;
  url: string;
  endpoint: string;
}

export interface DashboardSettings {
  title: string;
  links: SiteLink[];
}

/** What groups of requests are made of, as /internal/stats/history names it. */
export type GroupName = 'task' | 'client' | 'rank' | 'host' | 'model';
export type GroupNames = Partial<Record<GroupName, string>>;

/** Where the time of a mean turn went, in seconds. */
export type Split = Record<'line' | 'queue' | 'read' | 'write' | 'pause' | 'unknown', number>;

export interface HistoryPoint {
  t: string;
  count: number;
  turns: number;
  lost: number;
  median: number;
  p90: number;
  split?: Split;
}

export interface HistoryGroup {
  names: GroupNames;
  // The endpoint behind the peer named in `names.host`, when the answer says which it was.
  behind?: string;
  count: number;
  ends: Record<string, number>;
  refused: Record<string, number>;
  retried: number;
  went_ahead: number;
  paused: number;
  read_may_wait: number;
  turn_s?: Spread;
  split?: Split;
  uncached_tokens?: number;
  output_tokens?: number;
  read_tps?: number;
  write_tps?: number;
  points: HistoryPoint[];
}

export interface HistoryChange {
  names: GroupNames;
  behind?: string;
  kind: string;
  since: string;
  text: string;
  now_samples: number;
  before_samples: number;
}

export interface RequestHistory {
  from: string;
  to: string;
  since: string;
  step_s: number;
  by: GroupName[];
  groups: HistoryGroup[];
  more_groups: number;
  changes: HistoryChange[];
  on_disk: boolean;
  problem: string;
}
