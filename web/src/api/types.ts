// Mirrors of the Go API JSON types.

export interface SystemInfo {
  hostname: string;
  os: string;
  kernel: string;
  arch: string;
  cpuModel: string;
  cpuCores: number;
  memTotal: number;
  bootTime: number;
  version: string;
  mock: boolean;
}

export interface FeatureInfo {
  smart: boolean;
  snapraid: boolean;
  plex: boolean;
  apps: number;
  qbittorrent: boolean;
  minecraftRoot: string;
  minecraftRunAs?: string;
  power: boolean;
  updateRepo?: string;
  fanControl: boolean;
  fileRoots: number;
  terminal: boolean;
}

export interface PanelInfo {
  goVersion: string;
  pid: number;
  startedAt: number;
  dataDir: string;
  listen: string;
  tls: boolean;
  authMode: string;
  sessionHours: number;
  trustedProxies: number;
  features: FeatureInfo;
}

export interface NetRate {
  name: string;
  rxBps: number;
  txBps: number;
  rxTotal: number;
  txTotal: number;
}

export interface DiskRate {
  name: string;
  readBps: number;
  writeBps: number;
  utilPct: number;
}

export interface Temp {
  label: string;
  c: number;
}

export interface Snapshot {
  ts: number;
  cpu: number;
  perCore: number[];
  load: [number, number, number];
  memUsed: number;
  memTotal: number;
  memCached: number;
  swapUsed: number;
  swapTotal: number;
  net: NetRate[];
  disk: DiskRate[];
  temps: Temp[];
}

// Fans

export interface FanState {
  id: string;
  label: string; // custom name when set, else hardware label
  hwLabel?: string;
  rpm: number; // -1 = no tach
  dutyPct: number;
  mode: "auto" | "manual" | "curve";
  targetPct?: number;
  sourceTempC?: number;
  failsafe?: boolean;
  writable: boolean;
  err?: string;
}

export interface FanSensor {
  id: string;
  label: string;
  c: number;
}

export interface FanCurvePoint {
  tempC: number;
  dutyPct: number;
}

export interface FanSettings {
  mode: "auto" | "manual" | "curve";
  manualPct?: number;
  sensor?: string;
  points?: FanCurvePoint[];
}

export interface FansLive {
  fans: FanState[] | null;
  sensors: FanSensor[] | null;
}

export interface FansSnapshot {
  supported: boolean;
  control: boolean;
  fans: FanState[] | null;
  sensors: FanSensor[] | null;
  settings: Record<string, FanSettings> | null;
  names: Record<string, string> | null;
}

// Storage

export interface Branch {
  path: string;
  device: string;
  total: number;
  used: number;
}

export interface Pool {
  name: string;
  mount: string;
  fsType: string;
  total: number;
  used: number;
  branches: Branch[];
}

export interface MountInfo {
  mount: string;
  device: string;
  fsType: string;
  total: number;
  used: number;
}

export interface Smart {
  available: boolean;
  healthy?: boolean;
  powerOnHours?: number;
  reallocated?: number;
  pendingSectors?: number;
  crcErrors?: number;
  percentUsed?: number;
  mediaErrors?: number;
}

export interface Disk {
  name: string;
  device: string;
  model: string;
  serial?: string;
  sizeBytes: number;
  rotational: boolean;
  tempC?: number;
  smart: Smart;
}

export interface StorageOverview {
  pools: Pool[] | null;
  disks: Disk[] | null;
  mounts: MountInfo[] | null;
}

export interface SnapraidInfo {
  configured: boolean;
  installed: boolean;
  configPath?: string;
  parity?: string[];
  content?: string[];
  dataDisks?: string[];
}

// Services

export interface Service {
  unit: string;
  description: string;
  loadState: string;
  activeState: string;
  subState: string;
  since?: number;
  pid?: number;
  memBytes?: number;
  enabled?: string;
}

export interface ServicesResponse {
  services: Service[] | null;
  allowActions: boolean;
}

// Plex

export interface PlexSession {
  user: string;
  title: string;
  grandparent?: string;
  type: string;
  player: string;
  product: string;
  state: string;
  progressMs: number;
  durationMs: number;
  decision: string;
  bitrateKbps?: number;
}

export interface PlexLibrary {
  title: string;
  type: string;
  count: number;
}

export interface PlexStatus {
  configured: boolean;
  reachable: boolean;
  error?: string;
  version?: string;
  sessions: PlexSession[];
  libraries: PlexLibrary[];
}

// Minecraft

export type MCState = "stopped" | "starting" | "running" | "stopping" | "crashed";

/** One styled run of MOTD text (from the server-list ping). */
export interface MOTDSegment {
  text: string;
  color?: string; // minecraft color name or #rrggbb
  bold?: boolean;
  italic?: boolean;
  underline?: boolean;
  strike?: boolean;
}

export interface MCServer {
  id: string;
  name: string;
  dir: string;
  state: MCState;
  version?: string;
  software?: string;
  port?: number;
  onlinePlayers: string[] | null;
  maxPlayers?: number;
  startedAt?: number;
  pid?: number;
  cpuPct: number;
  memBytes: number;
  memMax?: number;
  mem?: string;
  java?: string;
  jar?: string;
  jvmArgs?: string[];
  aikar: boolean;
  autoStart: boolean;
  autoRestart: boolean;
  eulaAccepted: boolean;
  rconEnabled: boolean;
  lastExit?: string;
  motd?: MOTDSegment[];
  icon?: string; // data:image/png;base64,…
}

export interface LogLine {
  ts: number;
  level: string;
  text: string;
}

export interface PropEntry {
  key: string;
  value: string;
}

export interface BackupInfo {
  name: string;
  sizeBytes: number;
  createdAt: number;
}

export interface NamedPlayer {
  name: string;
  uuid?: string;
  level?: number;
  reason?: string;
}

export interface PlayerInfo {
  online: string[] | null;
  maxPlayers: number;
  whitelistEnabled: boolean;
  whitelist: NamedPlayer[] | null;
  ops: NamedPlayer[] | null;
  banned: NamedPlayer[] | null;
}

// Media apps (*arr suite, Overseerr/Jellyseerr)

export interface AppQueueItem {
  title: string;
  status: string;
  progress: number;
  timeLeft?: string;
}

export interface AppRequestCounts {
  pending: number;
  approved: number;
  processing: number;
  available: number;
  total: number;
}

export interface AppStatus {
  name: string;
  type: string;
  url: string;
  reachable: boolean;
  error?: string;
  version?: string;
  healthIssues: string[];
  queueCount: number;
  queue: AppQueueItem[];
  missing?: number;
  upcomingWeek?: number;
  requests?: AppRequestCounts;
}

export interface AppsResponse {
  configured: boolean;
  apps: AppStatus[] | null;
}

// qBittorrent

/**
 * Whether a still-downloading file can be started now without playback
 * catching up to the download. "unknown" means the torrent isn't matched to
 * a Radarr/Sonarr item, so its runtime is unknown.
 */
export interface QbitWatch {
  verdict: "ready" | "now" | "wait" | "stalled" | "paused" | "queued" | "unknown";
  etaSec?: number;
  waitSec?: number;
  runtimeSec?: number;
  sequential: boolean;
}

export interface QbitTorrent {
  hash: string;
  name: string;
  state: string;
  category?: string;
  tags?: string;
  sizeBytes: number;
  downloaded: number;
  leftBytes: number;
  progress: number; // 0-1
  dlSpeed: number; // bytes/s
  upSpeed: number;
  etaSec: number; // qBittorrent's estimate (0 = unknown)
  ratio: number;
  seeds: number;
  seedsTotal: number;
  peers: number;
  peersTotal: number;
  priority: number;
  sequential: boolean;
  firstLast: boolean;
  forceStart: boolean;
  addedOn: number; // unix seconds
  completedOn?: number;
  savePath?: string;
  contentPath?: string;
  availability?: number;
  tracker?: string;
  media?: string; // matched Radarr/Sonarr title
  mediaKind?: string;
  mediaApp?: string;
  runtimeSec?: number;
  watch: QbitWatch;
}

export interface QbitTransfer {
  dlSpeed: number;
  upSpeed: number;
  dlData: number;
  upData: number;
  dlLimit: number; // bytes/s, 0 = unlimited
  upLimit: number;
  altSpeed: boolean;
  connection: string;
  dhtNodes: number;
  freeSpace?: number;
  queueing: boolean;
}

export interface QbitStatus {
  configured: boolean;
  reachable: boolean;
  error?: string;
  version?: string;
  url?: string;
  allowActions: boolean;
  transfer: QbitTransfer;
  torrents: QbitTorrent[] | null;
  total: number;
}

export interface QbitFile {
  name: string;
  sizeBytes: number;
  progress: number;
  priority: number;
}

export interface QbitFilesResponse {
  files: QbitFile[] | null;
}

// Minecraft file manager / addons / map / setup

export interface FileEntry {
  name: string;
  dir: boolean;
  size: number;
  modTime: number;
}

export interface FilesResponse {
  path: string;
  entries: FileEntry[] | null;
}

export interface Addon {
  file: string;
  dir: string; // "plugins" | "mods"
  name: string;
  version?: string;
  enabled: boolean;
  sizeBytes: number;
}

export interface MapInfo {
  detected: boolean;
  type?: string;
  port?: number;
}

export interface MCCreateSpec {
  id: string;
  flavor: string;
  version: string;
  mem: string;
  port: number;
  motd: string;
  acceptEula: boolean;
}

// File manager

export interface FilesRoot {
  name: string;
  path: string;
  readOnly: boolean;
}

export interface FilesRootsResponse {
  configured: boolean;
  roots: FilesRoot[] | null;
}

export interface FilesListResponse {
  root: string;
  path: string;
  entries: FileEntry[] | null;
}

// Terminal

export interface TerminalSession {
  id: string;
  startedAt: number;
  lastActive: number;
}

export interface TerminalStatus {
  enabled: boolean;
  description?: string;
  maxSessions?: number;
  sessions?: TerminalSession[] | null;
}

// Scheduled tasks

export type ScheduleAction =
  | "mc.backup"
  | "mc.restart"
  | "mc.command"
  | "service.restart"
  | "snapraid.sync"
  | "snapraid.scrub";

export interface Schedule {
  id: string;
  name: string;
  enabled: boolean;
  every?: string; // "6h"
  daily?: string; // "04:00"
  weekly?: string; // "mon 04:30"
  action: ScheduleAction;
  server?: string;
  unit?: string;
  command?: string;
  keep?: number;
  onlyIfRunning?: boolean;
  nextRun: number;
  lastRun?: number;
  lastResult?: string;
}

export interface SchedulesResponse {
  schedules: Schedule[] | null;
}

// Jobs / audit

export interface Job {
  id: string;
  kind: string;
  target: string;
  startedAt: number;
  endedAt?: number;
  state: "running" | "done" | "failed" | "canceled";
  err?: string;
  output?: string[];
  dropped?: number;
}

export interface AuditEntry {
  ts: number;
  ip: string;
  action: string;
  target: string;
  detail?: string;
  ok: boolean;
  err?: string;
}

export interface AuditResponse {
  entries: AuditEntry[] | null;
  total: number;
}

export interface UpdateRelease {
  tag: string;
  notes: string;
  publishedAt: string;
  assetSize: number;
}

export interface UpdateStatus {
  configured: boolean;
  repo?: string;
  current: string;
  latest?: UpdateRelease | null;
  updateAvailable: boolean;
  error?: string;
}

// --- Organise (reviewed plans of moves over the pool) -------------------------

export type OrgOpState = "pending" | "done" | "failed" | "undone" | "attention" | "running" | "unknown";

export interface OrgBranch {
  path: string;
  mode: string;
}

export interface OrgRoot {
  name: string;
  path: string;
  merged: boolean;
  branches: OrgBranch[];
  protect: string[];
  pin: string[];
  duplicates?: string;
  transient: string[];
  problem?: string;
}

export interface OrgPlanSummary {
  id: string;
  title: string;
  root: string;
  createdAt?: string;
  createdBy?: string;
  importedAt?: number;
  importedBy?: string;
  archived: boolean;
  ops: number;
  counts: Partial<Record<OrgOpState, number>>;
  bytes: number;
  bytesDone: number;
  running?: string;
  problem?: string;
}

export interface OrgBatch {
  id: string;
  title: string;
  notes?: string;
  ops: number;
  counts: Partial<Record<OrgOpState, number>>;
  kinds: Record<string, number>;
  bytes: number;
}

export interface OrgPlanDetail extends OrgPlanSummary {
  notes?: string;
  duplicatesDir?: string;
  warnings: string[];
  batches: OrgBatch[];
  rootInfo?: OrgRoot;
}

export interface OrgItem {
  from: string;
  to: string;
}

export interface OrgCheck {
  ok: boolean;
  msg?: string;
  steps?: number;
  drives?: number;
  ts: number;
}

export interface OrgOp {
  id: string;
  batch: string;
  /** rmdir: remove an empty folder (from; to is empty). */
  kind: "move" | "gather" | "rmdir";
  from: string;
  to: string;
  type: "file" | "dir";
  bytes: number;
  with?: OrgItem[];
  keeper?: string;
  sidecar?: "match" | "move";
  note?: string;
  state: OrgOpState;
  msg?: string;
  ts?: number;
  check?: OrgCheck;
  canUndo: boolean;
}

export interface OrgOpsPage {
  ops: OrgOp[];
  total: number;
  offset: number;
  limit: number;
}

export interface OrgOverview {
  configured: boolean;
  roots: OrgRoot[];
  plans: OrgPlanSummary[];
}

export interface OrgStep {
  action: string;
  branch: string;
  from?: string;
  to?: string;
  path?: string;
}

export interface OrgRecord {
  seq: number;
  ts: number;
  type: string;
  op?: string;
  run?: string;
  mode?: string;
  n?: number;
  step?: OrgStep;
  undo?: boolean;
  state?: OrgOpState;
  msg?: string;
  by?: string;
}
