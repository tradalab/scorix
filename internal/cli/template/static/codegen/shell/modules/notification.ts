
export interface NotificationNotifyRequest {
  title?: string;
  text?: string;
  level?: string;
  id?: string;
  actions?: NotificationAction[];
}

export interface NotificationAction {
  key?: string;
  label?: string;
}

export interface NotificationNotifyResponse {
  clickable: boolean;
}

export interface NotificationScheduleRequest {
  items?: NotificationScheduledNotify[];
}

export interface NotificationScheduledNotify {
  at?: number;
  title?: string;
  text?: string;
  id?: string;
  actions?: NotificationAction[];
}

export interface NotificationCancelRequest {
  ids?: string[];
}

export interface NotificationDelivery {
  enabled: boolean;
  exactAlarms: boolean;
  unrestricted: boolean;
}

export interface NotificationSettingsRequest {
  page?: string;
}

export interface NotificationActivation {
  id: string;
  action: string;
}

export const notification = {
  notify: (params?: NotificationNotifyRequest) => scorix.invoke<NotificationNotifyResponse>("mod:notification:Notify", params),
  /** Schedule replaces every pending notification, so an app recomputes its list on each start rather than tracking what it set before; an empty list cancels them all. Android only. */
  schedule: (params?: NotificationScheduleRequest) => scorix.invoke<string>("mod:notification:Schedule", params),
  /** Add schedules more notifications beside the pending ones, replacing any pending one of the same ID. Every item needs an ID, which Cancel takes. Android only. */
  add: (params?: NotificationScheduleRequest) => scorix.invoke<string>("mod:notification:Add", params),
  /** Cancel drops the pending notifications of these IDs and takes down any of them already shown; an unknown ID is skipped. Android only. */
  cancel: (params?: NotificationCancelRequest) => scorix.invoke<string>("mod:notification:Cancel", params),
  /** Pending lists the notifications still to come, soonest first, as stored by the host, so it holds across a restart. Android only. */
  pending: () => scorix.invoke<NotificationScheduleRequest | null>("mod:notification:Pending"),
  /** Delivery reports what decides whether a scheduled notification arrives on time, asking for nothing. Android only. */
  delivery: () => scorix.invoke<NotificationDelivery | null>("mod:notification:Delivery"),
  /** OpenSettings opens the system settings page where the user changes what Delivery reports. exact_alarms needs SCHEDULE_EXACT_ALARM in the app's manifest. Android only. */
  openSettings: (params?: NotificationSettingsRequest) => scorix.invoke<string>("mod:notification:OpenSettings", params),
  onActivated: (cb: (e: NotificationActivation) => void) => scorix.on("mod:notification:activated", cb),
};
