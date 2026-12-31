
export interface GooglesigninRequest {
  serverClientId?: string;
  nonce?: string;
  auto?: boolean;
}

export interface GooglesigninCredential {
  idToken: string;
  email: string;
  displayName?: string;
}

export const googlesignin = {
  signIn: (params?: GooglesigninRequest) => scorix.invoke<GooglesigninCredential | null>("mod:googlesignin:SignIn", params),
  signOut: () => scorix.invoke<void>("mod:googlesignin:SignOut"),
};
