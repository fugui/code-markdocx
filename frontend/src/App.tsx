import React, { useCallback, useEffect, useState } from 'react';
import { BrowserRouter, Link, Navigate, Route, Routes, useLocation } from 'react-router-dom';
import { FileCode2, ListChecks, Loader2, LogOut, Moon, Sun, UploadCloud } from 'lucide-react';
import {
  AUTH_TOKEN_KEY,
  ConfirmProvider,
  ErrorBoundary,
  ToastProvider,
  UnifiedLogin,
  setupFetchInterceptor,
  useTheme,
} from '@code/common';
import { fetchCurrentUser } from './api/client';
import { MODULE_BASE_PATH, MODULE_TITLE } from './constants';
import { LibraryPage } from './pages/LibraryPage';
import { canViewLibrary } from './utils/markdocxUtils';
import { JobsPage } from './pages/JobsPage';
import { WorkbenchPage } from './pages/WorkbenchPage';
import type { CurrentUserInfo } from './types/api';

setupFetchInterceptor({ appPrefix: MODULE_BASE_PATH });

export interface AppProps {
  isEmbedded?: boolean;
}

const EmbeddedRoutes: React.FC = () => {
  const defaultTarget = `${MODULE_BASE_PATH}/workbench`;
  return (
    <div className="code-markdocx-root is-embedded">
      <Routes>
        <Route path="/" element={<Navigate to={defaultTarget} replace />} />
        <Route path={MODULE_BASE_PATH} element={<Navigate to={defaultTarget} replace />} />
        <Route path={`${MODULE_BASE_PATH}/`} element={<Navigate to={defaultTarget} replace />} />

        <Route path="/workbench" element={<WorkbenchPage routePrefix={MODULE_BASE_PATH} />} />
        <Route
          path={`${MODULE_BASE_PATH}/workbench`}
          element={<WorkbenchPage routePrefix={MODULE_BASE_PATH} />}
        />

        <Route path="/admin" element={<LibraryPage routePrefix={MODULE_BASE_PATH} />} />
        <Route
          path={`${MODULE_BASE_PATH}/admin`}
          element={<LibraryPage routePrefix={MODULE_BASE_PATH} />}
        />
        <Route path="/jobs" element={<JobsPage routePrefix={MODULE_BASE_PATH} />} />
        <Route
          path={`${MODULE_BASE_PATH}/jobs`}
          element={<JobsPage routePrefix={MODULE_BASE_PATH} />}
        />

        <Route path="/jobs/:jobId" element={<WorkbenchPage routePrefix={MODULE_BASE_PATH} />} />
        <Route
          path={`${MODULE_BASE_PATH}/jobs/:jobId`}
          element={<WorkbenchPage routePrefix={MODULE_BASE_PATH} />}
        />

        <Route path="*" element={<Navigate to={defaultTarget} replace />} />
      </Routes>
    </div>
  );
};

const StandaloneShell: React.FC = () => {
  const location = useLocation();
  const { theme, toggleTheme } = useTheme('light');
  const isAdminPage = location.pathname === '/admin';
  const isJobs = location.pathname === '/jobs';

  const [checkingAuth, setCheckingAuth] = useState(true);
  const [currentUser, setCurrentUser] = useState<CurrentUserInfo | null>(null);

  const verifyAuth = useCallback(async () => {
    const token = localStorage.getItem(AUTH_TOKEN_KEY);
    if (!token) {
      setCurrentUser(null);
      setCheckingAuth(false);
      return;
    }
    try {
      const me = await fetchCurrentUser();
      setCurrentUser(me);
    } catch {
      setCurrentUser(null);
    } finally {
      setCheckingAuth(false);
    }
  }, []);

  useEffect(() => {
    void verifyAuth();
    const handleAuthChange = () => {
      void verifyAuth();
    };
    window.addEventListener('auth-change', handleAuthChange);
    return () => window.removeEventListener('auth-change', handleAuthChange);
  }, [verifyAuth]);

  const handleLogout = () => {
    localStorage.removeItem(AUTH_TOKEN_KEY);
    setCurrentUser(null);
    window.dispatchEvent(new Event('auth-change'));
  };

  if (checkingAuth) {
    return (
      <div className="code-markdocx-root is-standalone">
        <div className="code-markdocx-empty">
          <Loader2 size={24} className="code-markdocx-spin" />
          <span>正在校验登录状态...</span>
        </div>
      </div>
    );
  }

  if (!currentUser) {
    return (
      <UnifiedLogin
        systemName={MODULE_TITLE}
        systemSubtitle="文档转译 · 独立审阅"
        systemDesc="系统保存原件和标准转换结果。个人历史支持独立审阅、AI 排版与打包导出。"
        onLoginSuccess={() => void verifyAuth()}
      />
    );
  }

  return (
    <div className="code-markdocx-root is-standalone">
      <header className="code-markdocx-topbar">
        <div className="code-markdocx-topbar-brand">
          <FileCode2 size={20} />
          <span className="code-markdocx-brand-title">{MODULE_TITLE}</span>
          <span className="code-markdocx-brand-sub">Code-Markdocx</span>
        </div>

        <nav className="code-markdocx-topbar-nav">
          <Link
            to="/workbench"
            className={`code-markdocx-nav-link ${!isJobs && !isAdminPage ? 'is-active' : ''}`}
          >
            <UploadCloud size={15} />
            <span>转换工作台</span>
          </Link>
          <Link
            to="/jobs"
            className={`code-markdocx-nav-link ${isJobs ? 'is-active' : ''}`}
          >
            <ListChecks size={15} />
            <span>历史文档</span>
          </Link>
          {canViewLibrary(currentUser.roles) && (
            <Link to="/admin" className={`code-markdocx-nav-link ${isAdminPage ? 'is-active' : ''}`}>文档管理</Link>
          )}
          <span className="code-markdocx-user-badge" title={currentUser.email || currentUser.username}>
            {currentUser.name || currentUser.username}
          </span>
          <button
            type="button"
            className="code-markdocx-btn is-ghost is-sm"
            onClick={handleLogout}
            title="退出登录"
          >
            <LogOut size={15} />
          </button>
          <button
            type="button"
            className="code-markdocx-btn is-ghost is-sm"
            onClick={toggleTheme}
            title="切换亮/暗主题"
          >
            {theme === 'dark' ? <Sun size={16} /> : <Moon size={16} />}
          </button>
        </nav>
      </header>

      <main className="code-markdocx-main">
        <Routes>
          <Route path="/" element={<Navigate to="/workbench" replace />} />
          <Route path="/workbench" element={<WorkbenchPage routePrefix="" />} />
          {canViewLibrary(currentUser.roles) && (
            <Route path="/admin" element={<LibraryPage routePrefix="" />} />
          )}
          <Route path="/jobs" element={<JobsPage routePrefix="" />} />
          <Route path="/jobs/:jobId" element={<WorkbenchPage routePrefix="" />} />
          <Route path="*" element={<Navigate to="/workbench" replace />} />
        </Routes>
      </main>
    </div>
  );
};

export const App: React.FC<AppProps> = ({ isEmbedded = false }) => {
  if (isEmbedded) {
    return (
      <ErrorBoundary title="Word 转 Markdown 子应用异常">
        <ToastProvider>
          <ConfirmProvider>
            <EmbeddedRoutes />
          </ConfirmProvider>
        </ToastProvider>
      </ErrorBoundary>
    );
  }

  return (
    <ErrorBoundary title="Word 转 Markdown 运行异常">
      <ToastProvider>
        <ConfirmProvider>
          <BrowserRouter>
            <StandaloneShell />
          </BrowserRouter>
        </ConfirmProvider>
      </ToastProvider>
    </ErrorBoundary>
  );
};

export default App;
