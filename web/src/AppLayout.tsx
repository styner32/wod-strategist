import { Outlet, Link, useLocation } from 'react-router-dom';
import { useAuth } from './auth/useAuth';

function isNavActive(pathname: string, to: string) {
  if (to === '/') {
    return pathname === '/' || pathname.startsWith('/sessions/');
  }
  if (to === '/stretches') {
    return pathname === '/stretches' || pathname.startsWith('/stretches/');
  }
  return pathname === to;
}

function NavLink({ to, children }: { to: string; children: React.ReactNode }) {
  const location = useLocation();
  const isActive = isNavActive(location.pathname, to);
  return (
    <Link
      to={to}
      aria-current={isActive ? 'page' : undefined}
      className={`min-h-10 inline-flex items-center px-3 py-2 rounded-lg text-sm font-medium transition-colors ${
        isActive
          ? 'bg-accent/10 text-accent'
          : 'text-text-secondary hover:text-text-primary hover:bg-bg-tertiary'
      }`}
    >
      {children}
    </Link>
  );
}

const MOBILE_TABS = [
  { to: '/', label: '기록', icon: '📋', emphasize: false },
  { to: '/upload', label: '업로드', icon: '＋', emphasize: true },
  { to: '/stretches', label: '스트레칭', icon: '🧘', emphasize: false },
  { to: '/more', label: '더보기', icon: '☰', emphasize: false },
] as const;

export function AppLayout() {
  const { user, logout } = useAuth();
  const location = useLocation();

  return (
    <div className="min-h-screen flex flex-col">
      {/* Header */}
      <header className="border-b border-border bg-bg-secondary/50 backdrop-blur-sm sticky top-0 z-50">
        <div className="max-w-7xl mx-auto px-4 sm:px-6 h-14 flex items-center justify-between gap-2 min-w-0">
          <div className="flex items-center gap-6 min-w-0">
            <Link
              to="/"
              className="shrink-0 text-lg font-bold bg-gradient-to-r from-accent to-purple-400 bg-clip-text text-transparent"
            >
              FormBuddy
            </Link>
            <nav aria-label="데스크톱 메뉴" className="hidden md:flex items-center gap-1">
              <NavLink to="/">기록</NavLink>
              <NavLink to="/upload">업로드</NavLink>
              <NavLink to="/stretches">스트레칭</NavLink>
              <NavLink to="/more">더보기</NavLink>
            </nav>
          </div>

          <div className="hidden md:flex items-center gap-3 shrink-0">
            <span className="text-sm text-text-muted">
              {user?.username}
            </span>
            <button
              type="button"
              onClick={logout}
              className="min-h-10 px-2.5 text-sm text-text-secondary hover:text-text-primary transition-colors cursor-pointer rounded-lg hover:bg-bg-tertiary"
            >
              로그아웃
            </button>
          </div>

          <div className="flex md:hidden items-center gap-2 min-w-0">
            <Link
              to="/more"
              aria-label="계정 및 더보기"
              className="min-h-10 max-w-[140px] inline-flex items-center rounded-full border border-border bg-bg-elevated px-3 text-xs font-medium text-text-secondary hover:text-text-primary truncate"
            >
              <span className="truncate">{user?.username || '계정'}</span>
            </Link>
          </div>
        </div>
      </header>

      {/* Main content */}
      <main className="flex-1 px-4 sm:px-6 py-5 sm:py-8 pb-24 md:pb-8">
        <Outlet />
      </main>

      {/* Footer */}
      <footer className="hidden md:block border-t border-border py-4">
        <p className="text-center text-xs text-text-muted">
          FormBuddy — 운동 영상 AI 분석
        </p>
      </footer>

      {/* Mobile Bottom Tab Bar */}
      <nav
        aria-label="주요 메뉴"
        className="md:hidden fixed inset-x-0 bottom-0 z-40 border-t border-border bg-bg-secondary/95 backdrop-blur-md pb-[env(safe-area-inset-bottom)]"
      >
        <div className="grid grid-cols-4">
          {MOBILE_TABS.map((tab) => {
            const active = isNavActive(location.pathname, tab.to);
            return (
              <Link
                key={tab.to}
                to={tab.to}
                aria-current={active ? 'page' : undefined}
                className={`min-h-14 flex flex-col items-center justify-center gap-0.5 text-xs font-medium transition-colors ${
                  active ? 'text-accent' : 'text-text-secondary hover:text-text-primary'
                }`}
              >
                {tab.emphasize ? (
                  <span
                    aria-hidden="true"
                    className={`inline-flex h-7 w-10 items-center justify-center rounded-full text-sm font-bold ${
                      active
                        ? 'bg-accent text-white'
                        : 'bg-accent/15 text-accent border border-accent/30'
                    }`}
                  >
                    {tab.icon}
                  </span>
                ) : (
                  <span aria-hidden="true" className="text-base leading-none">
                    {tab.icon}
                  </span>
                )}
                <span>{tab.label}</span>
              </Link>
            );
          })}
        </div>
      </nav>
    </div>
  );
}
