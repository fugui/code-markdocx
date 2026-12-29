import React, { useCallback, useEffect, useState } from 'react';
import { Link, useNavigate, useSearchParams } from 'react-router-dom';
import { Clock, Download, ExternalLink, Loader2, RefreshCw, RotateCcw, Trash2 } from 'lucide-react';
import {
  Pagination,
  TableToolbar,
  useConfirm,
  useDebounce,
  useToast,
} from '@code/common';
import {
  deleteJob,
  downloadJobExport,
  extendJobRetention,
  fetchJobs,
  reconvertJob,
} from '../api/client';
import type { JobSummary, UserQuotaInfo } from '../types/api';
import {
  computeQuotaPercent,
  formatBytes,
  formatRemainingRetention,
} from '../utils/markdocxUtils';

export interface JobsPageProps {
  routePrefix: string;
}

const VALID_PAGE_SIZES = new Set([15, 25, 50, 100]);

export const JobsPage: React.FC<JobsPageProps> = ({ routePrefix }) => {
  const navigate = useNavigate();
  const { showToast } = useToast();
  const confirm = useConfirm();
  const [searchParams, setSearchParams] = useSearchParams();

  const rawPage = Number(searchParams.get('page') || '1');
  const rawPageSize = Number(searchParams.get('pageSize') || '25');
  const page = Number.isFinite(rawPage) && rawPage > 0 ? Math.floor(rawPage) : 1;
  const pageSize = VALID_PAGE_SIZES.has(rawPageSize) ? rawPageSize : 25;
  const statusFilter = searchParams.get('status') || 'all';
  const urlQuery = searchParams.get('q') || '';

  const [searchInput, setSearchInput] = useState(urlQuery);
  const debouncedSearch = useDebounce(searchInput, 250);

  const [jobs, setJobs] = useState<JobSummary[]>([]);
  const [total, setTotal] = useState(0);
  const [quota, setQuota] = useState<UserQuotaInfo | null>(null);
  const [loading, setLoading] = useState(true);
  const [busyId, setBusyId] = useState<string | null>(null);

  useEffect(() => {
    setSearchInput(urlQuery);
  }, [urlQuery]);

  const updateParams = useCallback(
    (patch: Record<string, string | number | undefined>) => {
      setSearchParams(
        (prev) => {
          const next = new URLSearchParams(prev);
          for (const [k, v] of Object.entries(patch)) {
            if (v === undefined || v === '' || (k === 'status' && v === 'all')) {
              next.delete(k);
            } else {
              next.set(k, String(v));
            }
          }
          return next;
        },
        { replace: true },
      );
    },
    [setSearchParams],
  );

  useEffect(() => {
    if (debouncedSearch.trim() !== urlQuery.trim()) {
      updateParams({ q: debouncedSearch.trim(), page: 1 });
    }
  }, [debouncedSearch, urlQuery, updateParams]);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      const res = await fetchJobs({
        page,
        page_size: pageSize,
        q: urlQuery,
        status: statusFilter,
      });
      setJobs(res.jobs || []);
      setTotal(res.total || 0);
      setQuota(res.quota || null);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '加载历史文档列表失败', 'error');
    } finally {
      setLoading(false);
    }
  }, [page, pageSize, urlQuery, statusFilter, showToast]);

  useEffect(() => {
    void load();
  }, [load]);

  const handleExtend = async (job: JobSummary) => {
    if (busyId) {
      return;
    }
    setBusyId(job.id);
    try {
      const res = await extendJobRetention(job.id);
      setJobs((prev) =>
        prev.map((item) => (item.id === job.id ? { ...item, expires_at: res.expires_at } : item)),
      );
      showToast(`已将「${job.filename}」保留期顺延 ${res.retention_days} 天`, 'success');
    } catch (err) {
      showToast(err instanceof Error ? err.message : '顺延保留期失败', 'error');
    } finally {
      setBusyId(null);
    }
  };

  const handleDownload = async (job: JobSummary) => {
    if (busyId) {
      return;
    }
    setBusyId(job.id);
    try {
      await downloadJobExport(job.id, false, job.filename);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '下载失败', 'error');
    } finally {
      setBusyId(null);
    }
  };

  const handleReconvert = async (job: JobSummary) => {
    if (busyId || !job.document_id) {
      return;
    }
    const ok = await confirm({
      title: '确认重新转换',
      content: `将基于系统保存的原件「${job.filename}」沿用原转换参数强制重新转换，并生成一条新的历史记录（原记录与编辑内容会保留）。确认继续吗？`,
      confirmText: '开始重新转换',
      cancelText: '取消',
      type: 'warning',
    });
    if (!ok) {
      return;
    }
    setBusyId(job.id);
    try {
      const created = await reconvertJob(job.id);
      showToast(`已为「${created.filename}」发起重新转换`, 'success');
      navigate(`${routePrefix}/jobs/${created.id}`);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '重新转换失败', 'error');
    } finally {
      setBusyId(null);
    }
  };

  const handleDelete = async (job: JobSummary) => {
    const ok = await confirm({
      title: '确认删除历史文档',
      content: `删除后将清除「${job.filename}」的个人工作副本及编辑，且不可恢复。系统原件、标准结果和上传记录按独立策略保留。确认继续吗？`,
      confirmText: '确认删除',
      cancelText: '取消',
      type: 'danger',
    });
    if (!ok) {
      return;
    }
    setBusyId(job.id);
    try {
      await deleteJob(job.id);
      showToast('已删除历史文档', 'success');
      void load();
    } catch (err) {
      showToast(err instanceof Error ? err.message : '删除失败', 'error');
    } finally {
      setBusyId(null);
    }
  };

  const hasActiveFilter = Boolean(urlQuery.trim() || (statusFilter && statusFilter !== 'all'));
  const jobsPercent = quota ? computeQuotaPercent(quota.used_jobs, quota.max_jobs) : 0;
  const storagePercent = quota ? computeQuotaPercent(quota.used_bytes, quota.max_bytes) : 0;

  return (
    <div className="code-markdocx-container">
      <div className="code-markdocx-card">
        <div className="code-markdocx-card-header">
          <div>
            <h2 className="code-markdocx-section-title">我的历史文档</h2>
            <p className="code-markdocx-muted">
              仅本人可见与可操作 · 默认持久化保留 {quota?.retention_days ?? 30} 天，支持随时继续审阅、AI 排版或打包导出。
            </p>
          </div>
          <div className="code-markdocx-header-actions">
            <Link to={`${routePrefix}/workbench`} className="code-markdocx-btn is-primary is-sm">
              上传新文档
            </Link>
            <button
              type="button"
              className="code-markdocx-btn is-secondary is-sm"
              onClick={() => void load()}
            >
              <RefreshCw size={14} />
              <span>刷新</span>
            </button>
          </div>
        </div>

        {quota && (
          <div className="code-markdocx-quota-bar">
            <div className="code-markdocx-quota-item">
              <div className="code-markdocx-quota-label">
                <span>文档配额</span>
                <strong>
                  {quota.used_jobs} / {quota.max_jobs} 篇
                </strong>
              </div>
              <div className="code-markdocx-quota-track">
                <div
                  className={`code-markdocx-quota-fill ${jobsPercent >= 85 ? 'is-warn' : ''}`}
                  style={{ width: `${jobsPercent}%` }}
                />
              </div>
            </div>
            <div className="code-markdocx-quota-item">
              <div className="code-markdocx-quota-label">
                <span>存储空间</span>
                <strong>
                  {formatBytes(quota.used_bytes)} / {formatBytes(quota.max_bytes)}
                </strong>
              </div>
              <div className="code-markdocx-quota-track">
                <div
                  className={`code-markdocx-quota-fill ${storagePercent >= 85 ? 'is-warn' : ''}`}
                  style={{ width: `${storagePercent}%` }}
                />
              </div>
            </div>
          </div>
        )}

        <TableToolbar
          search={searchInput}
          onSearchChange={setSearchInput}
          searchPlaceholder="搜索文件名..."
          filters={[
            {
              key: 'status',
              label: '状态',
              value: statusFilter,
              onChange: (val) => updateParams({ status: val, page: 1 }),
              options: [
                { value: 'all', label: '全部状态' },
                { value: 'done', label: '已完成' },
                { value: 'running', label: '转译中' },
                { value: 'failed', label: '失败/中断' },
              ],
            },
          ]}
          totalCount={total}
          hasActiveFilter={hasActiveFilter}
          onReset={() => {
            setSearchInput('');
            updateParams({ q: '', status: 'all', page: 1 });
          }}
        />

        {loading ? (
          <div className="code-markdocx-empty">
            <Loader2 size={20} className="code-markdocx-spin" />
            <span>正在加载历史文档...</span>
          </div>
        ) : jobs.length === 0 ? (
          <div className="code-markdocx-empty">
            <span>
              {hasActiveFilter ? '没有匹配筛选条件的历史文档。' : '暂无已转换的历史文档记录。'}
            </span>
            <Link to={`${routePrefix}/workbench`} className="code-markdocx-btn is-primary is-sm">
              上传 .docx 开始转换
            </Link>
          </div>
        ) : (
          <>
            <div className="code-markdocx-table-wrap">
              <table className="code-markdocx-table">
                <thead>
                  <tr>
                    <th>文件名</th>
                    <th>状态</th>
                    <th>图片进度</th>
                    <th>输出体积</th>
                    <th>创建时间</th>
                    <th>剩余保留期</th>
                    <th>操作</th>
                  </tr>
                </thead>
                <tbody>
                  {jobs.map((j) => {
                    const ret = formatRemainingRetention(j.expires_at);
                    const isBusy = busyId === j.id;
                    return (
                      <tr key={j.id}>
                        <td>
                          <Link to={`${routePrefix}/jobs/${j.id}`} className="code-markdocx-link">
                            {j.filename}
                          </Link>
                        </td>
                        <td>
                          <span
                            className={`code-markdocx-pill ${
                              j.status === 'done'
                                ? 'is-success'
                                : j.status === 'failed'
                                  ? 'is-danger'
                                  : 'is-info'
                            }`}
                          >
                            {j.status}
                          </span>
                        </td>
                        <td>
                          {j.progress_done}/{j.progress_total} (共 {j.image_count} 图)
                        </td>
                        <td>{formatBytes(j.byte_size)}</td>
                        <td>{new Date(j.created_at).toLocaleString()}</td>
                        <td>
                          <span
                            className={`code-markdocx-pill ${
                              ret.tone === 'danger'
                                ? 'is-danger'
                                : ret.tone === 'warning'
                                  ? 'is-warning'
                                  : 'is-neutral'
                            }`}
                            title={`到期时间: ${new Date(j.expires_at).toLocaleString()}`}
                          >
                            {ret.label}
                          </span>
                        </td>
                        <td>
                          <div className="code-markdocx-row-actions">
                            <Link
                              to={`${routePrefix}/jobs/${j.id}`}
                              className="code-markdocx-btn is-secondary is-sm"
                            >
                              <ExternalLink size={13} />
                              <span>审阅</span>
                            </Link>
                            {j.document_id && j.status !== 'running' && (
                              <button
                                type="button"
                                className={`code-markdocx-btn is-sm ${
                                  j.status === 'failed' ? 'is-primary' : 'is-secondary'
                                }`}
                                disabled={isBusy}
                                onClick={() => void handleReconvert(j)}
                                title="基于原件重新转换并创建新任务"
                              >
                                <RotateCcw size={13} />
                                <span>重新转换</span>
                              </button>
                            )}
                            <button
                              type="button"
                              className="code-markdocx-btn is-secondary is-sm"
                              disabled={isBusy}
                              onClick={() => void handleExtend(j)}
                              title="顺延保留期 30 天"
                            >
                              <Clock size={13} />
                              <span>顺延</span>
                            </button>
                            <button
                              type="button"
                              className="code-markdocx-btn is-secondary is-sm"
                              disabled={isBusy}
                              onClick={() => void handleDownload(j)}
                            >
                              <Download size={13} />
                              <span>.md</span>
                            </button>
                            <button
                              type="button"
                              className="code-markdocx-btn is-ghost is-sm"
                              disabled={isBusy}
                              onClick={() => void handleDelete(j)}
                              title="删除个人副本"
                            >
                              <Trash2 size={13} />
                            </button>
                          </div>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>

            <Pagination
              totalItems={total}
              page={page}
              pageSize={pageSize}
              onPageChange={(nextPage) => updateParams({ page: nextPage })}
              onPageSizeChange={(nextSize) => updateParams({ pageSize: nextSize, page: 1 })}
            />
          </>
        )}
      </div>
    </div>
  );
};
