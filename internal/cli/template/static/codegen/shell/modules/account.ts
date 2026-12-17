
export interface AccountSignInRequest {
  mode?: string;
}

export interface Account {
  id: string;
  issuer: string;
  subject: string;
  name?: string;
  email?: string;
  active: boolean;
}

export interface AccountRequest {
  id?: string;
}

export interface AccountDeviceCode {
  user_code: string;
  verification_uri: string;
  verification_uri_complete?: string;
  expires: string;
}

export const account = {
  signIn: (params?: AccountSignInRequest) => scorix.invoke<Account | null>("mod:account:SignIn", params),
  signOut: (params?: AccountRequest) => scorix.invoke<void>("mod:account:SignOut", params),
  accounts: () => scorix.invoke<Account[]>("mod:account:Accounts"),
  switch: (params?: AccountRequest) => scorix.invoke<void>("mod:account:Switch", params),
  /** UserInfo asks the issuer's userinfo endpoint about the active account with its access token. */
  userInfo: () => scorix.invoke<Record<string, unknown>>("mod:account:UserInfo"),
  onChanged: (cb: (e: Account[]) => void) => scorix.on("mod:account:changed", cb),
  onDeviceCode: (cb: (e: AccountDeviceCode) => void) => scorix.on("mod:account:deviceCode", cb),
};
