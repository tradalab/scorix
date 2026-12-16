
export interface SpeechText {
  text?: string;
  lang?: string;
  rate?: number;
  pitch?: number;
}

export interface SpeechLang {
  lang?: string;
}

export interface SpeechSupport {
  available: boolean;
  needs_data: boolean;
}

export const speech = {
  /** Speak resolves once the text is read; canceled when Stop or a later Speak cuts in, unsupported without a voice for lang. */
  speak: (params?: SpeechText) => scorix.invoke<void>("mod:speech:Speak", params),
  /** Stop cuts the text being read; nothing being read is not an error. */
  stop: () => scorix.invoke<void>("mod:speech:Stop"),
  /** Available says whether a voice reads lang (empty is the device language); needs_data when it is not downloaded yet. */
  available: (params?: SpeechLang) => scorix.invoke<SpeechSupport>("mod:speech:Available", params),
};
