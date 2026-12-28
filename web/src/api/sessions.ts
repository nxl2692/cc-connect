import api from './client';

export interface LastMessage {
  role: string;
  content: string;
  timestamp: string;
}

export interface Session {
  id: string;
  session_key: string;
  name: string;
  platform: string;
  agent_type: string;
  active: boolean;
  live: boolean;
  created_at: string;
  updated_at: string;
  history_count: number;
  last_message: LastMessage | null;
	user_id?: string;
  user_name?: string;
	chat_id?: string;
  chat_name?: string;
	chat_type?: string;
  agent_session_id?: string;
}

export interface SessionDetail extends Session {
  agent_session_id: string;
  history: { role: string; content: string; timestamp: string }[];
}

export const listSessions = (project: string, signal?: AbortSignal) =>
  api.get<{ sessions: Session[]; active_keys: Record<string, string> }>(`/projects/${project}/sessions`, undefined, signal);
export const getSession = (project: string, id: string, historyLimit?: number, signal?: AbortSignal) =>
  api.get<SessionDetail>(`/projects/${project}/sessions/${id}`, historyLimit ? { history_limit: String(historyLimit) } : undefined, signal);
export const createSession = (project: string, body: { session_key: string; name?: string }) =>
  api.post(`/projects/${project}/sessions`, body);
export const deleteSession = (project: string, id: string) => api.delete(`/projects/${project}/sessions/${id}`);
export const switchSession = (project: string, body: { session_key: string; session_id: string }) =>
  api.post(`/projects/${project}/sessions/switch`, body);
export const sendMessage = (project: string, body: { session_key: string; message: string }) =>
  api.post(`/projects/${project}/send`, body);

export interface ProgressEvent { kind: string; time: string; tool?: string; text?: string; status?: string }
export interface ProgressSession {
  key: string; session_id: string; session_key: string; name: string;
  platform: string; user_id: string; user_name: string; chat_name: string;
  status: string; started_at: string; updated_at: string; turn: number;
  tool_count: number; finished: boolean; request?: string; preview?: string; result?: string;
  events?: ProgressEvent[]; history?: { role: string; content: string; timestamp: string }[];
}
export interface ProgressQueuedRequest {
  key: string; queue_key: string; session_key: string; platform: string;
  user_id: string; user_name: string; chat_name: string; request: string;
  position: number; queued_at?: string; image_count: number; file_count: number;
  status?: 'queued' | 'choice_pending' | 'steering' | 'delivery_unknown';
}
export interface ProgressSnapshot { sampled_at: string; read_only: boolean; sessions: ProgressSession[]; selected: ProgressSession | null; queue: ProgressQueuedRequest[] }
export const getProjectProgress = (project: string, params: Record<string,string>, signal?: AbortSignal) =>
  api.get<ProgressSnapshot>(`/projects/${encodeURIComponent(project)}/progress`, params, signal);
