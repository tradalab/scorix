
export interface ReviewOutcome {
  shown: string;
}

export const review = {
  /** Request shows Play's review sheet, or the store listing when the app was not installed from Play or the sheet cannot appear. Play decides whether the sheet shows at all, so "flow" means it ran, not that the user rated. */
  request: () => scorix.invoke<ReviewOutcome | null>("mod:review:Request"),
};
