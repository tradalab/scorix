
export interface ReviewOutcome {
  shown: string;
}

export const review = {
  /** Request shows Play's review sheet, or the store listing when the app is not from Play or the sheet cannot appear. "flow" means the sheet ran, not that the user rated: Play decides whether it shows. */
  request: () => scorix.invoke<ReviewOutcome | null>("mod:review:Request"),
};
