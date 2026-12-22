const API_BASE = '/api/v1';

class ApiError extends Error {
  status: number;
  code?: string;
  constructor(message: string, status: number, code?: string) {
    super(message);
    this.name = 'ApiError';
    this.status = status;
    this.code = code;
  }
}

export function isFeaturePaused(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'FEATURE_PAUSED';
}

async function request<T>(
  path: string,
  options: RequestInit = {},
): Promise<T> {
  const url = `${API_BASE}${path}`;
  const headers: Record<string, string> = {
    'Content-Type': 'application/json',
    ...(options.headers as Record<string, string>),
  };

  const res = await fetch(url, {
    ...options,
    headers,
    credentials: 'include', // Send httpOnly cookies
  });

  if (res.status === 401) {
    const isLoginRequest = path === '/auth/web/login';
    const isOnLoginPage =
      typeof window !== 'undefined' && window.location?.pathname === '/login';
    if (!isLoginRequest && !isOnLoginPage && typeof window !== 'undefined') {
      window.location.href = '/login';
      throw new ApiError('Unauthorized', 401);
    }
    const body = await res.json().catch(() => ({
      error: '아이디 또는 비밀번호가 올바르지 않습니다.',
    }));
    throw new ApiError(
      body.error || '아이디 또는 비밀번호가 올바르지 않습니다.',
      401,
      body.error_code,
    );
  }

  if (!res.ok) {
    const body = await res.json().catch(() => ({ error: 'Unknown error' }));
    throw new ApiError(body.error || `Request failed: ${res.status}`, res.status, body.error_code);
  }

  // Handle 204 No Content
  if (res.status === 204) {
    return undefined as T;
  }

  return res.json();
}

export const api = {
  get: <T>(path: string, options: { signal?: AbortSignal } = {}) =>
    request<T>(path, { ...options, method: 'GET' }),
  post: <T>(path: string, body?: unknown) =>
    request<T>(path, {
      method: 'POST',
      body: body ? JSON.stringify(body) : undefined,
    }),
  put: <T>(path: string, body?: unknown) =>
    request<T>(path, {
      method: 'PUT',
      body: body ? JSON.stringify(body) : undefined,
    }),
  patch: <T>(path: string, body?: unknown) =>
    request<T>(path, {
      method: 'PATCH',
      body: body ? JSON.stringify(body) : undefined,
    }),
  delete: <T>(path: string, body?: unknown) =>
    request<T>(path, {
      method: 'DELETE',
      body: body ? JSON.stringify(body) : undefined,
    }),
};

export { ApiError };
