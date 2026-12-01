
export interface LinkOpened {
  url: string;
}

export const link = {
  /** Launch is the link the app was last opened with, for a page that loaded after mod:link:opened. */
  launch: () => scorix.invoke<LinkOpened | null>("mod:link:Launch"),
  onOpened: (cb: (e: LinkOpened) => void) => scorix.on("mod:link:opened", cb),
};
