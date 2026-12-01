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

export interface UpdaterProgress {
  version: string;
  done: number;
  total: number;
}

export interface UpdaterChannelInfo {
  current: string;
  available: string[];
}

export const updater = {
  checkForUpdate: () => scorix.invoke<UpdaterResult | null>("mod:updater:CheckForUpdate"),
  checkNow: () => scorix.invoke<UpdaterResult | null>("mod:updater:CheckNow"),
  fullUpdate: () => scorix.invoke<UpdaterResult | null>("mod:updater:FullUpdate"),
  downloadUpdate: () => scorix.invoke<UpdaterResult | null>("mod:updater:DownloadUpdate"),
  installUpdate: () => scorix.invoke<UpdaterResult | null>("mod:updater:InstallUpdate"),
  installOnQuit: () => scorix.invoke<void>("mod:updater:InstallOnQuit"),
  cancel: () => scorix.invoke<void>("mod:updater:Cancel"),
  skipVersion: (params: { version: string }) => scorix.invoke<void>("mod:updater:SkipVersion", params),
  setChannel: (params: { channel: string }) => scorix.invoke<void>("mod:updater:SetChannel", params),
  channel: () => scorix.invoke<UpdaterChannelInfo>("mod:updater:Channel"),
  onProgress: (cb: (p: UpdaterProgress) => void) => scorix.on("mod:updater:progress", cb),
  onDownloaded: (cb: (r: UpdaterResult) => void) => scorix.on("mod:updater:downloaded", cb),
};
