
export interface ShortcutList {
  items?: Shortcut[];
}

export interface Shortcut {
  id?: string;
  label?: string;
  icon?: string;
  route?: string;
}

export interface ShortcutIDs {
  ids?: string[];
}

export interface ShortcutLaunch {
  id: string;
  route: string;
}

export const shortcut = {
  /** Set adds the shortcuts, replacing any of the same id; it rejects invalid_request past the launcher's limit. */
  set: (params?: ShortcutList) => scorix.invoke<void>("mod:shortcut:Set", params),
  /** List returns the shortcuts Set added, not the static ones. */
  list: () => scorix.invoke<ShortcutList | null>("mod:shortcut:List"),
  /** Remove drops the shortcuts Set added under these ids; an unknown id is skipped. */
  remove: (params?: ShortcutIDs) => scorix.invoke<void>("mod:shortcut:Remove", params),
  /** Launch is the shortcut the app was last opened from, for a page that loaded after mod:shortcut:opened. */
  launch: () => scorix.invoke<ShortcutLaunch | null>("mod:shortcut:Launch"),
  onOpened: (cb: (e: ShortcutLaunch) => void) => scorix.on("mod:shortcut:opened", cb),
};
