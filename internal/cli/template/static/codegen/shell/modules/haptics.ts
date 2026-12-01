
export interface HapticsStyle {
  style?: string;
}

export const haptics = {
  /** Impact is a tap of weight light, medium (the default), heavy, rigid or soft. */
  impact: (params?: HapticsStyle) => scorix.invoke<void>("mod:haptics:Impact", params),
  /** Notification marks an outcome: success (the default), warning or error. */
  notification: (params?: HapticsStyle) => scorix.invoke<void>("mod:haptics:Notification", params),
  /** Selection is the light tick of a value changing under the finger. */
  selection: () => scorix.invoke<void>("mod:haptics:Selection"),
};
