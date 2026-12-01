
export interface AppupdateInfo {
  availability: string;
  version_code: number;
  staleness_days: number;
  priority: number;
  flexible: boolean;
  immediate: boolean;
  install_status: string;
}

export interface AppupdateStartRequest {
  mode?: string;
}

export interface AppupdateStartResult {
  accepted: boolean;
}

export interface AppupdateDownloaded {
  bytes: number;
}

export const appupdate = {
  /** Check asks Play whether a newer version is out. */
  check: () => scorix.invoke<AppupdateInfo | null>("mod:appupdate:Check"),
  /** Start opens Play's flexible or immediate update flow; Accepted is false when the user declined. */
  start: (params?: AppupdateStartRequest) => scorix.invoke<AppupdateStartResult | null>("mod:appupdate:Start", params),
  /** Complete installs a downloaded flexible update and restarts the app. */
  complete: () => scorix.invoke<void>("mod:appupdate:Complete"),
  onDownloaded: (cb: (e: AppupdateDownloaded) => void) => scorix.on("mod:appupdate:downloaded", cb),
};
