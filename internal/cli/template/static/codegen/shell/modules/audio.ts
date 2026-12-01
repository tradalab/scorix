
export interface AudioClip {
  id?: string;
  data?: string;
  music?: boolean;
}

export interface AudioID {
  id?: string;
}

export interface AudioPlayRequest {
  id?: string;
  volume?: number;
  rate?: number;
  loop?: number;
}

export interface AudioStream {
  stream?: number;
}

export interface AudioMusicRequest {
  id?: string;
  volume?: number;
  loop?: boolean;
}

export interface AudioVolume {
  volume?: number;
}

export const audio = {
  /** Load keeps an encoded clip (ogg, mp3, wav, m4a; base64 from JS) under its id, replacing one of the same id. */
  load: (params?: AudioClip) => scorix.invoke<void>("mod:audio:Load", params),
  /** Unload frees a clip and cancels a Load of it still in flight; an id never loaded is not an error. */
  unload: (params?: AudioID) => scorix.invoke<void>("mod:audio:Unload", params),
  /** Play starts an effect at volume 0-1 (default 1) and rate 0.5-2 (default 1); loop -1 repeats until Stop. */
  play: (params?: AudioPlayRequest) => scorix.invoke<AudioStream>("mod:audio:Play", params),
  /** Stop ends one playing effect; a stream already finished is not an error. */
  stop: (params?: AudioStream) => scorix.invoke<void>("mod:audio:Stop", params),
  /** MusicPlay replaces the current track; it loops unless loop is false, at volume 0-1 (default 1). */
  musicPlay: (params?: AudioMusicRequest) => scorix.invoke<void>("mod:audio:MusicPlay", params),
  /** MusicPause holds the track until MusicResume, also across the app leaving and coming back. */
  musicPause: () => scorix.invoke<void>("mod:audio:MusicPause"),
  /** MusicResume continues a paused track. */
  musicResume: () => scorix.invoke<void>("mod:audio:MusicResume"),
  /** MusicStop ends the track; MusicResume after it does nothing. */
  musicStop: () => scorix.invoke<void>("mod:audio:MusicStop"),
  /** MusicVolume sets the playing track's volume, 0-1, required; the next MusicPlay sets its own. */
  musicVolume: (params?: AudioVolume) => scorix.invoke<void>("mod:audio:MusicVolume", params),
};
