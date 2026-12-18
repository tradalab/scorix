
export interface UpdaterResult {
  has_update: boolean;
  new_version: string;
  notes: string;
  artifact_urls: string[];
  sig_base64: string;
  elevate: boolean;
  local_path: string;
  install: string;
  update_command: string;
  format: string;
  critical: boolean;
  pub_date: string;
  channel: string;
}

export interface UpdaterSkipRequest {
  version?: string;
}

export interface UpdaterChannelRequest {
  channel?: string;
}

export interface UpdaterChannelInfo {
  current: string;
  available: string[];
}

export interface UpdaterRollback {
  version: string;
}

export interface UpdaterProgress {
  version: string;
  done: number;
  total: number;
}

export const updater = {
  checkForUpdate: () => scorix.invoke<UpdaterResult | null>("mod:updater:CheckForUpdate"),
  checkNow: () => scorix.invoke<UpdaterResult | null>("mod:updater:CheckNow"),
  fullUpdate: () => scorix.invoke<UpdaterResult | null>("mod:updater:FullUpdate"),
  downloadUpdate: () => scorix.invoke<UpdaterResult | null>("mod:updater:DownloadUpdate"),
  installUpdate: () => scorix.invoke<UpdaterResult | null>("mod:updater:InstallUpdate"),
  installOnQuit: () => scorix.invoke<void>("mod:updater:InstallOnQuit"),
  cancel: () => scorix.invoke<void>("mod:updater:Cancel"),
  skipVersion: (params?: UpdaterSkipRequest) => scorix.invoke<void>("mod:updater:SkipVersion", params),
  setChannel: (params?: UpdaterChannelRequest) => scorix.invoke<void>("mod:updater:SetChannel", params),
  channel: () => scorix.invoke<UpdaterChannelInfo | null>("mod:updater:Channel"),
  failedVersion: () => scorix.invoke<UpdaterRollback | null>("mod:updater:FailedVersion"),
  onProgress: (cb: (e: UpdaterProgress) => void) => scorix.on("mod:updater:progress", cb),
  onDownloaded: (cb: (e: UpdaterResult) => void) => scorix.on("mod:updater:downloaded", cb),
};
