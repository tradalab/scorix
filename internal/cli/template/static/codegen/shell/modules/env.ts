
export interface EnvInfo {
  platform: string;
  arch: string;
  appName: string;
  appVersion: string;
  locale: string;
  darkMode: boolean | null;
}

export interface EnvLanguage {
  language?: string;
  supported?: boolean;
}

export const env = {
  info: () => scorix.invoke<EnvInfo | null>("mod:env:Info"),
  /** Language reports the language the app picked for itself apart from the system's. */
  language: () => scorix.invoke<EnvLanguage | null>("mod:env:Language"),
  /** SetLanguage gives the app its own language through Android's per-app language setting; an empty one follows the system again. It does nothing before Android 13 and is unavailable on desktop. */
  setLanguage: (params?: EnvLanguage) => scorix.invoke<string>("mod:env:SetLanguage", params),
};
