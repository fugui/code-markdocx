import { MODULE_BASE_PATH } from '../constants';
import type {
  AdminReconvertResponse,
  BatchImagesMutationResponse,
  CurrentUserInfo,
  DiagramCategory,
  DiagramType,
  ExtendRetentionResponse,
  HealthInfo,
  ImageMutationResponse,
  JobDetail,
  JobListResponse,
  LayoutPolishResponse,
} from '../types/api';
import { parseContentDispositionFilename } from '../utils/markdocxUtils';

export function getApiBaseUrl(): string {
  if (
    typeof window !== 'undefined' &&
    Boolean((window as { __POWERED_BY_PORTAL__?: boolean }).__POWERED_BY_PORTAL__)
  ) {
    return `${MODULE_BASE_PATH}/api`;
  }
  return '/api';
}

export function getImageUrl(jobId: string, imageId: string): string {
  return `${getApiBaseUrl()}/jobs/${encodeURIComponent(jobId)}/images/${encodeURIComponent(imageId)}`;
}

export interface ExportUrlOptions {
  split?: boolean;
  bundle?: boolean;
}

export function getExportUrl(jobId: string, opts: boolean | ExportUrlOptions = false): string {
  const base = `${getApiBaseUrl()}/jobs/${encodeURIComponent(jobId)}/export`;
  const normalized: ExportUrlOptions = typeof opts === 'boolean' ? { split: opts } : opts;
  const params = new URLSearchParams();
  if (normalized.split) {
    params.set('split', 'true');
  }
  if (normalized.bundle) {
    params.set('bundle', 'true');
  }
  const qs = params.toString();
  return qs ? `${base}?${qs}` : base;
}

export async function requestJson<T>(path: string, init?: RequestInit): Promise<T> {
  const resp = await fetch(`${getApiBaseUrl()}${path}`, init);
  if (!resp.ok) {
    let msg = `请求失败 (${resp.status})`;
    try {
      const body = (await resp.json()) as { error?: string };
      if (body.error) {
        msg = body.error;
      }
    } catch {
      // ignore non-json
    }
    throw new Error(msg);
  }
  return (await resp.json()) as T;
}

export interface FetchJobsParams {
  page?: number;
  page_size?: number;
  q?: string;
  status?: string;
}

export function fetchHealth(): Promise<HealthInfo> {
  return requestJson<HealthInfo>('/health');
}

export function fetchCurrentUser(): Promise<CurrentUserInfo> {
  return requestJson<CurrentUserInfo>('/auth/me');
}

export function fetchJobs(params: FetchJobsParams = {}): Promise<JobListResponse> {
  const qs = new URLSearchParams();
  if (params.page && params.page > 0) {
    qs.set('page', String(params.page));
  }
  if (params.page_size && params.page_size > 0) {
    qs.set('page_size', String(params.page_size));
  }
  if (params.q && params.q.trim()) {
    qs.set('q', params.q.trim());
  }
  if (params.status && params.status !== 'all') {
    qs.set('status', params.status);
  }
  const suffix = qs.toString();
  return requestJson<JobListResponse>(suffix ? `/jobs?${suffix}` : '/jobs');
}

export function fetchJobDetail(jobId: string): Promise<JobDetail> {
  return requestJson<JobDetail>(`/jobs/${encodeURIComponent(jobId)}`);
}

export function extendJobRetention(jobId: string): Promise<ExtendRetentionResponse> {
  return requestJson<ExtendRetentionResponse>(`/jobs/${encodeURIComponent(jobId)}/extend`, {
    method: 'POST',
  });
}

export function deleteJob(jobId: string): Promise<{ deleted: boolean }> {
  return requestJson<{ deleted: boolean }>(`/jobs/${encodeURIComponent(jobId)}`, {
    method: 'DELETE',
  });
}

export async function fetchAuthenticatedBlob(url: string, signal?: AbortSignal): Promise<Blob> {
  const resp = await fetch(url, { signal });
  if (!resp.ok) {
    let msg = `请求失败 (${resp.status})`;
    try {
      const body = (await resp.json()) as { error?: string };
      if (body.error) {
        msg = body.error;
      }
    } catch {
      // ignore non-json
    }
    throw new Error(msg);
  }
  return resp.blob();
}

export async function downloadJobExport(
  jobId: string,
  opts: boolean | ExportUrlOptions = false,
  fallbackBase = 'converted',
): Promise<void> {
  const normalized: ExportUrlOptions = typeof opts === 'boolean' ? { split: opts } : opts;
  const url = getExportUrl(jobId, normalized);
  const resp = await fetch(url);
  if (!resp.ok) {
    let msg = `导出失败 (${resp.status})`;
    try {
      const body = (await resp.json()) as { error?: string };
      if (body.error) {
        msg = body.error;
      }
    } catch {
      // ignore non-json
    }
    throw new Error(msg);
  }

  const blob = await resp.blob();
  const base = fallbackBase.replace(/\.docx$/i, '') || 'converted';
  const defaultSuffix = normalized.bundle
    ? normalized.split
      ? '-split-bundle.zip'
      : '-bundle.zip'
    : normalized.split
      ? '-split.zip'
      : '.md';
  const filename = parseContentDispositionFilename(
    resp.headers.get('Content-Disposition'),
    `${base}${defaultSuffix}`,
  );

  const objectUrl = URL.createObjectURL(blob);
  const anchor = document.createElement('a');
  anchor.href = objectUrl;
  anchor.download = filename;
  anchor.style.display = 'none';
  document.body.appendChild(anchor);
  anchor.click();
  document.body.removeChild(anchor);
  window.setTimeout(() => {
    URL.revokeObjectURL(objectUrl);
  }, 1000);
}

export interface CreateJobParams {
  file: File;
  glossary: string;
  strip_toc: boolean;
  strip_cover: boolean;
  strip_revision_table: boolean;
  skip_vlm: boolean;
  keep_unconverted_originals: boolean;
  ai_layout_polish?: boolean;
  force_reconvert?: boolean;
}

export function createJob(params: CreateJobParams): Promise<JobDetail> {
  const form = new FormData();
  form.append('file', params.file);
  form.append('glossary', params.glossary);
  form.append('strip_toc', String(params.strip_toc));
  form.append('strip_cover', String(params.strip_cover));
  form.append('strip_revision_table', String(params.strip_revision_table));
  form.append('skip_vlm', String(params.skip_vlm));
  form.append('keep_unconverted_originals', String(params.keep_unconverted_originals));
  form.append('force_reconvert', String(Boolean(params.force_reconvert)));
  form.append('ai_layout_polish', String(Boolean(params.ai_layout_polish)));
  return requestJson<JobDetail>('/jobs', {
    method: 'POST',
    body: form,
  });
}

export interface PatchImageParams {
  category?: DiagramCategory;
  diagram_type?: DiagramType;
  mermaid_code?: string;
  markdown_table?: string;
  code_language?: string;
  code_content?: string;
  summary?: string;
  skipped?: boolean;
  keep_original?: boolean;
}

export function patchImage(
  jobId: string,
  imageId: string,
  body: PatchImageParams,
): Promise<ImageMutationResponse> {
  return requestJson<ImageMutationResponse>(
    `/jobs/${encodeURIComponent(jobId)}/images/${encodeURIComponent(imageId)}`,
    {
      method: 'PATCH',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    },
  );
}

export interface KeepOriginalsBatchParams {
  image_ids?: string[];
  keep_original?: boolean;
}

export function keepOriginalsBatch(
  jobId: string,
  body: KeepOriginalsBatchParams = { keep_original: true },
): Promise<BatchImagesMutationResponse> {
  return requestJson<BatchImagesMutationResponse>(
    `/jobs/${encodeURIComponent(jobId)}/images/keep-originals`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    },
  );
}

export interface RetryImageParams {
  mermaid_error?: string;
  instruction?: string;
}

export function retryImage(
  jobId: string,
  imageId: string,
  body: RetryImageParams,
): Promise<ImageMutationResponse> {
  return requestJson<ImageMutationResponse>(
    `/jobs/${encodeURIComponent(jobId)}/images/${encodeURIComponent(imageId)}/retry`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    },
  );
}

export function polishJobLayout(jobId: string): Promise<LayoutPolishResponse> {
  return requestJson<LayoutPolishResponse>(
    `/jobs/${encodeURIComponent(jobId)}/layout-polish`,
    {
      method: 'POST',
    },
  );
}

export function revertJobLayoutPolish(jobId: string): Promise<LayoutPolishResponse> {
  return requestJson<LayoutPolishResponse>(
    `/jobs/${encodeURIComponent(jobId)}/layout-polish/revert`,
    {
      method: 'POST',
    },
  );
}

export function reconvertJob(jobId: string): Promise<JobDetail> {
  return requestJson<JobDetail>(`/jobs/${encodeURIComponent(jobId)}/reconvert`, {
    method: 'POST',
  });
}

export interface AdminReconvertParams {
  conversion_id?: string;
  filename?: string;
}

export function reconvertAdminDocument(
  documentId: string,
  body: AdminReconvertParams = {},
): Promise<AdminReconvertResponse> {
  return requestJson<AdminReconvertResponse>(
    `/admin/documents/${encodeURIComponent(documentId)}/reconvert`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    },
  );
}
