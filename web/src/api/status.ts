import api from './client';

export interface SystemStatus {
  version: string;
  uptime_seconds: number;
  connected_platforms: string[];
  projects_count: number;
  read_only_progress?: boolean;
  /** Chat apps that report a problem. */
  degraded_platforms?: { name: string; reason: string; since: string }[] | null;
  bridge_adapters: { platform: string; project: string; capabilities: string[] }[];
}

export const getStatus = (signal?: AbortSignal) => api.get<SystemStatus>('/status', undefined, signal);

export interface UsageUser {
  platform: string;
  user_id: string;
  user_name: string;
  last_seen: string;
  started_at?: string;
  projects: string[];
  processing_sessions: number;
  queued_messages: number;
}

export interface UsageSnapshot {
  sampled_at: string;
  window_seconds: number;
  using_users: number;
  running_users: number;
  queued_users: number;
  recent_users: number;
  processing_sessions: number;
  queued_messages: number;
  users: UsageUser[];
}

export const getUsage = (signal?: AbortSignal) => api.get<UsageSnapshot>('/usage', undefined, signal);
export const restartSystem = (body?: { session_key?: string; platform?: string }) => api.post('/restart', body);
export const reloadConfig = () => api.post<{ message: string; projects_added: string[]; projects_removed: string[]; projects_updated: string[] }>('/reload');
