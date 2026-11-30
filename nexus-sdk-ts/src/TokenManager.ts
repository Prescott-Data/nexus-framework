import { LRUCache } from 'lru-cache';
import type { NexusTokenInfo } from './types.js';

export class TokenManager {
  private cache: LRUCache<string, NexusTokenInfo>;

  constructor() {
    this.cache = new LRUCache({
      max: 1000,
      ttl: 1000 * 60 * 60 * 24, // 24 hours max TTL in cache
    });
  }

  // Each account has its own entry: a token for one account is never handed out
  // for another. Without an account the key is what it always was (the default
  // account's token).
  private getCacheKey(workspaceId: string, provider: string, account?: string): string {
    const base = `${workspaceId}:${provider}`;
    return account ? `${base}\u0000${account}` : base;
  }

  public getToken(workspaceId: string, provider: string, account?: string): NexusTokenInfo | null {
    const key = this.getCacheKey(workspaceId, provider, account);
    const tokenInfo = this.cache.get(key);

    if (!tokenInfo) {
      return null;
    }

    const bufferMs = 30 * 1000;
    const now = Date.now();

    if (now > (tokenInfo.expiresAt - bufferMs)) {
      this.cache.delete(key);
      return null;
    }

    return tokenInfo;
  }

  public setToken(workspaceId: string, provider: string, tokenInfo: NexusTokenInfo, account?: string): void {
    const key = this.getCacheKey(workspaceId, provider, account);
    this.cache.set(key, tokenInfo);
  }

  public clearToken(workspaceId: string, provider: string, account?: string): void {
    const key = this.getCacheKey(workspaceId, provider, account);
    this.cache.delete(key);
  }
}
