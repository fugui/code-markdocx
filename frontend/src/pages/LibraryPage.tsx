import { useEffect, useState } from 'react';
import { useNavigate, useSearchParams } from 'react-router-dom';
import { ExternalLink, Loader2, RefreshCw, RotateCcw, X } from 'lucide-react';
import { Pagination, useConfirm, useToast } from '@code/common';
import { getApiBaseUrl, reconvertAdminDocument, requestJson } from '../api/client';
import { AuthImage } from '../components/AuthImage';
import { MarkdownRenderer } from '../components/MarkdownRenderer';
import { useAuthAssetUrlMap } from '../hooks/useAuthBlobUrl';
import { formatBytes, reuseRate } from '../utils/markdocxUtils';
import type { ImageState, JobOptions } from '../types/api';

interface DocumentRow {
  id: string;
  filename: string;
  file_size: number;
  created_at: string;
  last_upload_at: string;
  uploads: number;
  users: number;
  versions: number;
  latest_status?: string;
}

interface UploadRow {
  id: string;
  document_id: string;
  conversion_id: string;
  owner_name: string;
  owner_user_id: number;
  mode: string;
  filename: string;
  created_at: string;
  finished_at: string | null;
  status: string;
}

interface Version {
  id: string;
  model: string;
  pipeline_version: string;
  options_json: string;
  status: string;
  created_at: string;
  finished_at: string | null;
  storage_bytes: number;
}

interface Stats {
  documents: number;
  uploads: number;
  conversions: number;
  hits: number;
  joined: number;
  uploaded_bytes: number;
  original_bytes: number;
  result_bytes: number;
}

interface Preview {
  id: string;
  markdown: string;
  images: ImageState[];
}

interface RecentReconvertJob {
  jobId: string;
  filename: string;
  mode: string;
}

type ListData<T> = { items: T[]; total: number };
const modes: Record<string, string> = {
  new: '新转换', forced: '强制重转', joined: '合并执行', hit: '缓存命中', legacy: '旧任务',
};
const statuses: Record<string, string> = {
  running: '转换中', done: '已完成', failed: '失败', partial: '部分完成',
};
const statusTone = (status?: string) => {
  switch (status) {
    case 'done':
      return 'is-success';
    case 'partial':
      return 'is-warning';
    case 'failed':
      return 'is-danger';
    case 'running':
      return 'is-info';
    default:
      return 'is-neutral';
  }
};
const date = (value: string) => new Date(value).toLocaleString('zh-CN', { hour12: false });
const duration = (item: Version | UploadRow) => item.finished_at
  ? `${Math.max(0, Date.parse(item.finished_at) - Date.parse(item.created_at))} ms` : '—';
const previewable = (status: string) => status === 'done' || status === 'partial';
const imageUrl = (id: string, image: string) =>
  `${getApiBaseUrl()}/admin/conversions/${encodeURIComponent(id)}/images/${encodeURIComponent(image)}`;

function StatusBadge({ status }: { status?: string }) {
  if (!status) {
    return <span className="code-markdocx-muted">—</span>;
  }
  return (
    <span className={`code-markdocx-pill ${statusTone(status)}`}>
      {statuses[status] || status}
    </span>
  );
}

function Resource<T>({ path, children }: { path: string; children: (value: T) => React.ReactNode }) {
  const [result, setResult] = useState<{ path: string; data?: T; error?: string }>();
  useEffect(() => {
    const controller = new AbortController();
    void requestJson<T>(`/admin/${path}`, { signal: controller.signal })
      .then((data) => { if (!controller.signal.aborted) setResult({ path, data }); })
      .catch((err: Error) => {
        if (!controller.signal.aborted) setResult({ path, error: err.message });
      });
    return () => controller.abort();
  }, [path]);
  if (result?.path !== path) return <p className="code-markdocx-muted">正在读取…</p>;
  if (!result.data) return <p role="alert" className="code-markdocx-alert is-danger">{result.error}</p>;
  return children(result.data);
}

function ImageReview({ image, id }: { image: ImageState; id: string }) {
  const [open, setOpen] = useState(false);
  return (
    <details className="code-markdocx-library-image" onToggle={(event) => setOpen(event.currentTarget.open)}>
      <summary>{image.image_id} · {image.caption || image.orig_filename}</summary>
      {open && image.has_image_file && <AuthImage src={imageUrl(id, image.image_id)} alt={image.caption || image.image_id} />}
      <p>{image.summary || image.skip_reason || image.vector_warning || image.error}</p>
      {image.mermaid_code && <pre>{image.mermaid_code}</pre>}
    </details>
  );
}

function ResultPreview({ data }: { data: Preview }) {
  const assets = useAuthAssetUrlMap(data, imageUrl);
  return <>
    <h3 className="code-markdocx-section-title">标准转换结果 · 只读</h3>
    <MarkdownRenderer markdown={data.markdown} assetUrlMap={assets} readOnly />
    {data.images.map((image) => (
      <ImageReview key={image.image_id} image={image} id={data.id} />
    ))}
  </>;
}

function StorageStats({ data }: { data: Stats }) {
  const entries = [
    ['受理上传', data.uploads], ['独立原件', data.documents], ['实际转换', data.conversions],
    ['复用率', reuseRate(data.hits, data.joined, data.uploads)],
    ['缓存命中', data.hits], ['合并执行', data.joined],
    ['累计上传', formatBytes(data.uploaded_bytes)], ['原件存储', formatBytes(data.original_bytes)],
    ['去重节省', formatBytes(data.uploaded_bytes - data.original_bytes)], ['标准产物', formatBytes(data.result_bytes)],
  ];
  return <>
    <p className="code-markdocx-muted">统计保留期内的系统资产，复用率包含缓存命中和合并执行。旧任务和个人副本不计入。</p>
    <dl className="code-markdocx-library-stats">
      {entries.map(([label, value]) => <div key={label}><dt>{label}</dt><dd>{value}</dd></div>)}
    </dl>
  </>;
}

function versionOptions(version: Version) {
  const opts: JobOptions = JSON.parse(version.options_json);
  return [
    opts.skip_vlm ? '跳过识图' : version.model || '未配置模型',
    opts.strip_toc && '去目录', opts.strip_cover && '去封面', opts.strip_revision_table && '去修订表',
    opts.keep_unconverted_originals && '保留原图', opts.ai_layout_polish && 'AI 排版',
  ].filter(Boolean).join(' · ');
}

export interface LibraryPageProps {
  routePrefix: string;
}

export function LibraryPage({ routePrefix }: LibraryPageProps) {
  const navigate = useNavigate();
  const confirm = useConfirm();
  const { showToast } = useToast();
  const [params, setParams] = useSearchParams();
  const tab = params.get('tab') || 'documents';
  const doc = params.get('doc');
  const version = params.get('version');
  const keyword = params.get('q') || '';
  const rawPage = Number(params.get('page'));
  const page = Number.isSafeInteger(rawPage) && rawPage > 0 ? rawPage : 1;
  const size = Number(params.get('pageSize'));
  const pageSize = [15, 25, 50, 100].includes(size) ? size : 25;
  const [refresh, setRefresh] = useState(0);
  const [reconvertingKey, setReconvertingKey] = useState<string | null>(null);
  const [recentJob, setRecentJob] = useState<RecentReconvertJob | null>(null);

  const update = (values: Record<string, string>) => {
    const next = new URLSearchParams(params);
    for (const [key, value] of Object.entries(values)) {
      if (value) next.set(key, value);
      else next.delete(key);
    }
    setParams(next);
  };
  const query = new URLSearchParams({ page: String(page), page_size: String(pageSize), q: keyword });
  if (doc) query.set('document_id', doc);
  const uploads = tab === 'uploads' || Boolean(doc);
  const pagination = (total: number) => (
    <Pagination totalItems={total} page={page} pageSize={pageSize}
      onPageChange={(p) => update({ page: String(p) })}
      onPageSizeChange={(s) => update({ page: '1', pageSize: String(s) })} />
  );
  const openDoc = (id: string, selected = '') => update({ doc: id, version: selected, page: '1', q: '' });
  const openVersion = (id: string) => update({ version: id });

  const handleReconvert = async (target: {
    key: string;
    documentId: string;
    conversionId?: string;
    filename?: string;
    label: string;
  }) => {
    if (reconvertingKey) {
      return;
    }
    const ok = await confirm({
      title: '确认重新转换',
      content: `将基于系统保存的原件「${target.label}」强制发起一次新的标准转换。原有历史版本会保留，且会同步为当前账号创建一条可查看进度的转换任务。确认继续吗？`,
      confirmText: '开始重新转换',
      cancelText: '取消',
      type: 'warning',
    });
    if (!ok) {
      return;
    }
    setReconvertingKey(target.key);
    try {
      const resp = await reconvertAdminDocument(target.documentId, {
        conversion_id: target.conversionId,
        filename: target.filename,
      });
      setRecentJob({
        jobId: resp.job.id,
        filename: resp.job.filename,
        mode: resp.mode,
      });
      showToast(
        resp.mode === 'joined'
          ? `「${resp.job.filename}」已有同参数任务执行中，已合并关注`
          : `已为「${resp.job.filename}」发起重新转换`,
        'success',
      );
      setRefresh((n) => n + 1);
    } catch (err) {
      showToast(err instanceof Error ? err.message : '重新转换失败', 'error');
    } finally {
      setReconvertingKey(null);
    }
  };

  const renderReconvertBtn = (target: {
    key: string;
    documentId: string;
    conversionId?: string;
    filename?: string;
    label: string;
    status?: string;
  }) => {
    const isBusy = reconvertingKey === target.key;
    const isRunning = target.status === 'running';
    const highlight = target.status === 'failed' || target.status === 'partial';
    return (
      <button
        type="button"
        className={`code-markdocx-btn is-sm ${highlight ? 'is-primary' : 'is-secondary'}`}
        disabled={Boolean(reconvertingKey) || isRunning}
        title={isRunning ? '当前正在转换中，请稍候' : '基于系统保存的原件强制重新转换'}
        onClick={() => void handleReconvert(target)}
      >
        {isBusy ? <Loader2 size={13} className="code-markdocx-spin" /> : <RotateCcw size={13} />}
        <span>{isBusy ? '提交中' : '重新转换'}</span>
      </button>
    );
  };

  return (
    <div className="code-markdocx-container">
      <section className="code-markdocx-card">
        <div className="code-markdocx-card-header">
          <h2 className="code-markdocx-section-title">文档管理</h2>
          <div className="code-markdocx-header-actions">
            {Object.entries({ documents: '全部文档', uploads: '转换记录', stats: '存储统计' }).map(([key, label]) => (
              <button key={key} className={`code-markdocx-btn is-sm ${tab === key ? 'is-primary' : 'is-secondary'}`}
                onClick={() => setParams({ tab: key })}>{label}</button>
            ))}
            <button className="code-markdocx-btn is-sm is-ghost" onClick={() => setRefresh(refresh + 1)}>
              <RefreshCw size={14} />
              <span>刷新</span>
            </button>
          </div>
        </div>
        {recentJob && (
          <div className="code-markdocx-alert is-info" role="status">
            <span>
              已提交「{recentJob.filename}」
              {recentJob.mode === 'joined' ? '（已合并至同参数运行中任务）' : '的新一轮标准转换'}。
            </span>
            <div className="code-markdocx-header-actions">
              <button
                type="button"
                className="code-markdocx-btn is-primary is-sm"
                onClick={() => navigate(`${routePrefix}/jobs/${recentJob.jobId}`)}
              >
                <ExternalLink size={13} />
                <span>前往工作台查看进度</span>
              </button>
              <button
                type="button"
                className="code-markdocx-btn is-ghost is-sm"
                aria-label="关闭提示"
                onClick={() => setRecentJob(null)}
              >
                <X size={14} />
              </button>
            </div>
          </div>
        )}
        {tab === 'stats' ? (
          <Resource<Stats> key={refresh} path="stats">{(data) => <StorageStats data={data} />}</Resource>
        ) : <>
          {doc && (
            <Resource<{ document: DocumentRow; versions: Version[] }> key={refresh} path={`documents/${encodeURIComponent(doc)}`}>
              {({ document, versions }) => <>
                <div className="code-markdocx-card-header">
                  <div className="code-markdocx-library-hash">
                    <strong>原件 · {formatBytes(document.file_size)}</strong>
                    <p className="code-markdocx-muted">SHA-256 {document.id}</p>
                    <p className="code-markdocx-muted">首次上传于 {date(document.created_at)}，最近上传于 {date(document.last_upload_at)}</p>
                  </div>
                  <div className="code-markdocx-header-actions">
                    {renderReconvertBtn({
                      key: `doc-head-${document.id}`,
                      documentId: document.id,
                      label: document.id.slice(0, 12),
                      status: versions[0]?.status,
                    })}
                    <button className="code-markdocx-btn is-sm is-secondary" onClick={() => openDoc('')}>返回列表</button>
                  </div>
                </div>
                <div className="code-markdocx-table-wrap">
                  <table className="code-markdocx-table">
                    <thead><tr><th>标准版本</th><th>引擎与选项</th><th>创建时间</th><th>耗时</th><th>大小</th><th>状态</th><th>操作</th></tr></thead>
                    <tbody>{versions.map((v) => <tr key={v.id}>
                      <td><button disabled={!previewable(v.status)} onClick={() => openVersion(v.id === version ? '' : v.id)}
                        className={`code-markdocx-btn is-sm ${v.id === version ? 'is-primary' : 'is-secondary'}`}>
                        {v.id === version ? '收起' : '预览'} {v.id.slice(0, 8)}</button></td>
                      <td>v{v.pipeline_version} · {versionOptions(v)}</td><td>{date(v.created_at)}</td>
                      <td>{duration(v)}</td><td>{formatBytes(v.storage_bytes)}</td>
                      <td><StatusBadge status={v.status} /></td>
                      <td>
                        <div className="code-markdocx-row-actions">
                          {renderReconvertBtn({
                            key: `ver-${v.id}`,
                            documentId: document.id,
                            conversionId: v.id,
                            label: `版本 ${v.id.slice(0, 8)}`,
                            status: v.status,
                          })}
                        </div>
                      </td>
                    </tr>)}</tbody>
                  </table>
                </div>
                {version && versions.some((v) => v.id === version && previewable(v.status)) &&
                  <Resource<Preview> key={version} path={`conversions/${encodeURIComponent(version)}`}>
                    {(data) => <ResultPreview data={data} />}
                  </Resource>}
                <h3 className="code-markdocx-section-title">该原件的上传记录</h3>
              </>}
            </Resource>
          )}
          <form key={keyword} className="code-markdocx-library-search" onSubmit={(event) => {
            event.preventDefault();
            update({ q: String(new FormData(event.currentTarget).get('q') || '').trim(), page: '1' });
          }}>
            <input name="q" type="search" className="code-markdocx-input" aria-label="查询关键词"
              defaultValue={keyword} placeholder={uploads ? '文件名或上传人' : '历史文件名或 SHA-256'} />
            <button className="code-markdocx-btn is-secondary is-sm">查询</button>
          </form>
          {uploads ? (
            <Resource<ListData<UploadRow>> key={refresh} path={`uploads?${query}`}>
              {({ items, total }) => <>
                <div className="code-markdocx-table-wrap">
                  <table className="code-markdocx-table">
                    <thead><tr><th>上传文件</th><th>上传人</th><th>方式</th><th>上传时间</th><th>耗时</th><th>状态</th><th>操作</th></tr></thead>
                    <tbody>{items.map((u) => <tr key={u.id}>
                      <td>{u.document_id ? <button className="code-markdocx-btn is-ghost is-sm"
                        onClick={() => openDoc(u.document_id, u.conversion_id)}>{u.filename}</button> : u.filename}</td>
                      <td>{u.owner_name} #{u.owner_user_id}</td><td>{modes[u.mode]}</td>
                      <td>{date(u.created_at)}</td><td>{duration(u)}</td>
                      <td><StatusBadge status={u.status} /></td>
                      <td>
                        {u.document_id ? (
                          <div className="code-markdocx-row-actions">
                            {renderReconvertBtn({
                              key: `up-${u.id}`,
                              documentId: u.document_id,
                              conversionId: u.conversion_id,
                              filename: u.filename,
                              label: u.filename,
                              status: u.status,
                            })}
                          </div>
                        ) : <span className="code-markdocx-muted">—</span>}
                      </td>
                    </tr>)}</tbody>
                  </table>
                </div>
                {!items.length && <p className="code-markdocx-muted">没有匹配的上传记录。</p>}
                {pagination(total)}
              </>}
            </Resource>
          ) : (
            <Resource<ListData<DocumentRow>> key={refresh} path={`documents?${query}`}>
              {({ items, total }) => <>
                <div className="code-markdocx-table-wrap">
                  <table className="code-markdocx-table">
                    <thead><tr><th>首次上传文件名</th><th>大小</th><th>上传人数</th><th>上传次数</th><th>版本数</th><th>最新状态</th><th>首次上传</th><th>最近上传</th><th>操作</th></tr></thead>
                    <tbody>{items.map((d) => <tr key={d.id}>
                      <td><button className="code-markdocx-btn is-ghost is-sm" onClick={() => openDoc(d.id)}>{d.filename}</button></td>
                      <td>{formatBytes(d.file_size)}</td><td>{d.users}</td><td>{d.uploads}</td><td>{d.versions}</td>
                      <td><StatusBadge status={d.latest_status} /></td>
                      <td>{date(d.created_at)}</td><td>{date(d.last_upload_at)}</td>
                      <td>
                        <div className="code-markdocx-row-actions">
                          {renderReconvertBtn({
                            key: `doc-${d.id}`,
                            documentId: d.id,
                            filename: d.filename,
                            label: d.filename,
                            status: d.latest_status,
                          })}
                        </div>
                      </td>
                    </tr>)}</tbody>
                  </table>
                </div>
                {!items.length && <p className="code-markdocx-muted">没有匹配的原件。升级前的任务可在转换记录中查看。</p>}
                {pagination(total)}
              </>}
            </Resource>
          )}
        </>}
      </section>
    </div>
  );
}
