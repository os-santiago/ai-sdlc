export type Nullable<T> = T | null;

export interface FactoryWindow {
  from?: string;
  to?: string;
  now: string;
  events: number;
  source?: string;
  span?: string;
  truncated?: boolean;
}

export interface FactoryYield {
  flows: number;
  delivered: number;
  failed: number;
  inProgress: number;
  blocked: number;
  terminal: number;
  firstPass: number;
  repairedTerminal: number;
  repairedDelivered: number;
  successRate: Nullable<number>;
  firstPassYield: Nullable<number>;
  repairRecovery: Nullable<number>;
  // Delivered (merged) flows by production state; zero without the outer
  // loop (issue #1580). Optional for documents from older servers.
  inProduction?: number;
  deliveryInProgress?: number;
  deliveryStopped?: number;
}

export interface FactoryFailure {
  category: string;
  station: string;
  cause: string;
  count: number;
}

export interface FactoryCause {
  station: string;
  cause: string;
}

export interface FactoryEvent {
  id: string;
  time: string;
  stage: string;
  step?: string;
  kind: string;
  diagnostic?: string;
  attempt?: number;
}

export interface FactoryMilestone {
  name: string;
  state: string;
  at?: string;
  attempt?: number;
  diagnostic?: string;
  inferred?: boolean;
  sub?: string;
  module?: string;
  trace?: string;
}

export interface FactoryProgress {
  reached: number;
  total: number;
  current?: string;
  stoppedAt?: string;
  cause?: string;
  attempt?: number;
  repair?: string;
  revision?: string;
  module?: string;
  superseded?: boolean;
  planUnknown?: boolean;
}

export interface FactoryModule {
  module: string;
  state: string;
  milestone: string;
  diagnostic?: string;
  at?: string;
}

export interface FactoryFlow {
  lane: string;
  repository?: string;
  issue?: number;
  outcome: string;
  category: string;
  station: string;
  cause?: string;
  trigger?: FactoryCause;
  state?: string;
  attempts: number;
  repaired?: boolean;
  repairOrigins?: string[];
  interruptions?: number;
  path: string[];
  decided: FactoryEvent;
  first: string;
  last: string;
  leadTimeMs?: number;
  milestones: FactoryMilestone[];
  progress: FactoryProgress;
  // A delivered flow's production state with the outer loop (issue #1580):
  // delivered-to-production, delivery-in-progress or delivery-stopped.
  production?: string;
  modules?: FactoryModule[];
  reviewFindings?: FactoryReviewFindings;
}

// The enumerated findings of the request for changes that refused a flow at
// review (issue #1504): failed acceptance criterion indexes (1 is the first
// criterion) and each distinct category and severity from closed sets. The
// reviewer's text is never part of it. `more` says further pairs were
// recorded than the event attribute could hold.
export interface FactoryReviewFindings {
  criteria: number[];
  findings: FactoryFinding[];
  more?: boolean;
}

export interface FactoryFinding {
  category: string;
  severity: string;
}

export interface FactoryStation {
  station: string;
  work: string;
  measured: boolean;
  completed: number;
  refused: number;
  stopped: number;
  wip: number;
  waits: number;
  waiting: number;
  staleWaiting: number;
  queueP50Ms: Nullable<number>;
  queueP90Ms: Nullable<number>;
  queueTotalMs: number;
  runs: number;
  processingP50Ms: Nullable<number>;
  processingP90Ms: Nullable<number>;
  processingTotalMs: number;
}

export interface FactoryBottleneck {
  station: string;
  metric: string;
  share?: number;
  loadMs?: number;
  wip: number;
  staleWaiting?: number;
}

export interface FactoryBucket {
  start: string;
  count: number;
}

export interface FactoryDelivery {
  id?: string;
  lane: string;
  issue?: number;
  time: string;
  leadTimeMs: number;
  attempt?: number;
}

export interface FactoryLots {
  bucket: string;
  buckets: FactoryBucket[];
  deliveries: FactoryDelivery[];
  count: number;
  leadP50Ms: Nullable<number>;
  leadP90Ms: Nullable<number>;
}

export interface FactoryBlockedModule {
  repository: string;
  module: string;
  since: string;
  incident: string;
  lane: string;
  issue?: number;
}

export interface FactoryIncident {
  id: string;
  time: string;
  lane: string;
  issue?: number;
  attempt?: number;
  station: string;
  kind: string;
  diagnostic: string;
  resolved: boolean;
  resolvedAt?: string;
  module?: string;
  blocking?: boolean;
  drill?: boolean;
  drillRollbackFailed?: boolean;
  deliveryStop?: boolean;
}

export interface FactoryIncidents {
  total: number;
  open: number;
  items: FactoryIncident[];
  blocked?: FactoryBlockedModule[];
  awaitingApproval?: FactoryBlockedModule[];
}

export interface FactoryDORA {
  windowDays: number;
  deployments: number;
  deploymentFrequency: Nullable<number>;
  productionChanges: number;
  changeFailures: number;
  pendingChanges: number;
  changeFailureRate: Nullable<number>;
  restored: number;
  openFailures: number;
  mttrP50Seconds: Nullable<number>;
  mttrP90Seconds: Nullable<number>;
  leadChanges: number;
  leadUnmeasured: number;
  leadTimeForChangesP50Seconds: Nullable<number>;
  leadTimeForChangesP90Seconds: Nullable<number>;
  drills?: number;
  drillsRolledBack?: number;
}

/** One derived engine rate (issue #1672); value is null without a denominator. */
export interface FactoryEngineRate {
  unit: string;
  numerator: number;
  denominator: number;
  value: number | null;
  unavailable: number;
}

export interface FactoryEngineMetrics {
  flows: number;
  delivered: number;
  attempts: number;
  toolCallEfficiency: FactoryEngineRate;
  budgetExhaustionRate: FactoryEngineRate & { byKind: { steps: FactoryEngineRate; seconds: FactoryEngineRate } };
  noChangeRate: FactoryEngineRate;
  usagePerDeliveredChange: FactoryEngineRate;
  /** Attempts without a valid run, or stopped before the worker exited (issue #1702): counted, never as zeros. Absent from older servers. */
  withoutTelemetry?: number;
  modelWaitShare: { unit: string; median: number | null; samples: number; unavailable: number };
}

/** The engine efficiency panel, engine.efficiency (ai-sdlc.flow-factory.engine-efficiency/v1). */
export interface FactoryEngineEfficiency {
  version: string;
  selfReported: true;
  metrics: FactoryEngineMetrics;
  byRevision: { revision: string; metrics: FactoryEngineMetrics }[];
}

export interface FactoryDocument {
  version: 'ai-sdlc.flow-factory/v1';
  window: FactoryWindow;
  yield: FactoryYield;
  failures: FactoryFailure[];
  flows: FactoryFlow[];
  stations: FactoryStation[];
  bottleneck?: FactoryBottleneck;
  lots: FactoryLots;
  incidents: FactoryIncidents;
  dora: FactoryDORA;
  outerLoop: boolean;
  productionUrl?: string;
  engine?: { efficiency?: FactoryEngineEfficiency };
}

/** Response of /api/factory?lane=<lane>: one flow, with the window of its lane's retained events. */
export interface FactoryFlowDocument {
  version: 'ai-sdlc.flow-factory/v1';
  window: FactoryWindow;
  outerLoop: boolean;
  productionUrl?: string;
  flow: FactoryFlow;
}

export interface ConsoleStatus {
  source?: string;
  healthy?: boolean;
  observedAt?: string;
  problem?: string;
}

export interface SnapshotDocument {
  version: string;
  cursor: number;
  next: number;
  more: boolean;
  gap?: boolean;
  status: ConsoleStatus;
  events: unknown[];
}

/** One ai-sdlc.flow-event (v3, with v2/v1 upgraded server-side). */
export interface FlowEvent {
  version: string;
  id: string;
  time: string;
  component: string;
  repository?: string;
  issue?: number;
  workItem?: string;
  attempt?: number;
  stage: string;
  step?: string;
  kind: string;
  work?: string;
  diagnostic?: string;
  durationMs?: number;
  latencyMs?: number;
  attributes?: Record<string, string>;
}

/** One event with its hub cursor, as carried by snapshots and SSE "flows" batches. */
export interface SnapshotElement {
  cursor: number;
  event: FlowEvent;
}

export interface FlowSnapshot {
  version: string;
  cursor: number;
  next: number;
  more: boolean;
  gap?: boolean;
  status: ConsoleStatus;
  events: SnapshotElement[];
}

/** SSE payloads on the /events stream (event name -> JSON payload):
 * - "status": ConsoleStatus
 * - "ready": { cursor: number } — replay finished, live entries follow
 * - "gap": { after: number } — entries after the cursor were evicted
 * - "flows": SnapshotElement[] — SSE id is the batch's last cursor (Last-Event-ID resumes)
 */
export interface StreamReady { cursor: number }
export interface StreamGap { after: number }

export interface WorkSplit {
  modelCalls: number;
  generativeMs: number;
  automatedSteps: number;
  automatedMs: number;
  toolRuns: number;
  activeMs: number;
}

/** Response of /api/work: generative vs automated work distribution. */
export interface WorkDocument {
  version: string;
  overall: WorkSplit;
  lanes: Record<string, WorkSplit>;
}
