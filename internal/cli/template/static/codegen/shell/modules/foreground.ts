
export interface ForegroundStartRequest {
  title?: string;
  text?: string;
}

export interface ForegroundAlertRequest {
  id?: string;
  title?: string;
  text?: string;
}

export const foreground = {
  /** Fault codes: invalid_request, denied (notifications refused or off), background (the app is not on screen), failed, unavailable. Starting again while running only replaces the text. */
  start: (params?: ForegroundStartRequest) => scorix.invoke<void>("mod:foreground:Start", params),
  /** Fault codes: not_running, unavailable. */
  update: (params: string) => scorix.invoke<void>("mod:foreground:Update", params),
  stop: () => scorix.invoke<void>("mod:foreground:Stop"),
  running: () => scorix.invoke<boolean>("mod:foreground:Running"),
  /** Fault codes: invalid_request, denied (notifications or the alarm channel off), unavailable. */
  alert: (params?: ForegroundAlertRequest) => scorix.invoke<void>("mod:foreground:Alert", params),
  clearAlert: (params: string) => scorix.invoke<void>("mod:foreground:ClearAlert", params),
};
