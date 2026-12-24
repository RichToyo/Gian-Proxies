export interface GitHubUserProfile {
  id: number;
  login: string;
  name: string | null;
  avatarUrl: string;
  profileUrl: string;
}

export type GitHubAuthUnavailableReason =
  | 'not_configured'
  | 'secure_storage_unavailable';

export type GitHubAuthState =
  | { status: 'unavailable'; reason: GitHubAuthUnavailableReason }
  | { status: 'signed_out' }
  | { status: 'signed_in'; user: GitHubUserProfile };
