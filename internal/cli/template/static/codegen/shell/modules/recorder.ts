
export interface RecorderStartRequest {
  max_ms?: number;
}

export interface RecorderStatus {
  recording: boolean;
  elapsed_ms: number;
  level: number;
}

export interface RecorderRecording {
  data: string;
  mime: string;
  duration_ms: number;
}

export const recorder = {
  /** Start records until Stop, max_ms (1-600000, default 600000) or the app leaving the screen; rejects busy and denied. */
  start: (params?: RecorderStartRequest) => scorix.invoke<RecorderStatus>("mod:recorder:Start", params),
  /** Stop ends the recording and hands over the m4a file (base64 to JS); not_found when nothing was recorded. */
  stop: () => scorix.invoke<RecorderRecording>("mod:recorder:Stop"),
  /** Cancel drops the recording; nothing recording is not an error. */
  cancel: () => scorix.invoke<void>("mod:recorder:Cancel"),
  /** Status reports the running time and the peak loudness (0-1) since the previous Status, for a level meter. */
  status: () => scorix.invoke<RecorderStatus>("mod:recorder:Status"),
};
