import { useEffect, useMemo, useState } from 'react';
import { fetchAuthenticatedBlob, getImageUrl } from '../api/client';
import type { JobDetail } from '../types/api';

export interface AuthBlobUrlState {
  blobUrl: string | null;
  loading: boolean;
  error: string | null;
}

export function useAuthBlobUrl(url: string | null): AuthBlobUrlState {
  const [state, setState] = useState<AuthBlobUrlState>({
    blobUrl: null,
    loading: Boolean(url),
    error: null,
  });

  useEffect(() => {
    if (!url) {
      setState({ blobUrl: null, loading: false, error: null });
      return;
    }

    let revoked = false;
    let activeObjectUrl: string | null = null;
    const controller = new AbortController();

    setState({ blobUrl: null, loading: true, error: null });

    void fetchAuthenticatedBlob(url, controller.signal)
      .then((blob) => {
        if (revoked) {
          return;
        }
        activeObjectUrl = URL.createObjectURL(blob);
        setState({ blobUrl: activeObjectUrl, loading: false, error: null });
      })
      .catch((err: unknown) => {
        if (revoked || (err instanceof DOMException && err.name === 'AbortError')) {
          return;
        }
        setState({
          blobUrl: null,
          loading: false,
          error: err instanceof Error ? err.message : '图片加载失败',
        });
      });

    return () => {
      revoked = true;
      controller.abort();
      if (activeObjectUrl) {
        URL.revokeObjectURL(activeObjectUrl);
      }
    };
  }, [url]);

  return state;
}

export function useAuthAssetUrlMap(job: Pick<JobDetail, 'id' | 'images'> | null, imageUrl = getImageUrl): Record<string, string> {
  const [urlMap, setUrlMap] = useState<Record<string, string>>({});

  const targetAssets = useMemo(() => {
    if (!job) {
      return [];
    }
    return job.images
      .filter((img) => img.has_image_file && Boolean(img.asset_filename) && img.keep_original)
      .map((img) => ({
        imageId: img.image_id,
        assetFilename: img.asset_filename!,
        apiUrl: imageUrl(job.id, img.image_id),
      }));
  }, [job, imageUrl]);

  const assetKey = useMemo(
    () => targetAssets.map((a) => `${a.imageId}:${a.assetFilename}`).join('|'),
    [targetAssets],
  );

  useEffect(() => {
    if (!job || targetAssets.length === 0) {
      setUrlMap({});
      return;
    }

    let cancelled = false;
    const controller = new AbortController();
    const createdUrls: string[] = [];

    const loadAll = async () => {
      const nextMap: Record<string, string> = {};
      await Promise.all(
        targetAssets.map(async (item) => {
          try {
            const blob = await fetchAuthenticatedBlob(item.apiUrl, controller.signal);
            if (cancelled) {
              return;
            }
            const objUrl = URL.createObjectURL(blob);
            createdUrls.push(objUrl);
            nextMap[`assets/${item.assetFilename}`] = objUrl;
            nextMap[`./assets/${item.assetFilename}`] = objUrl;
          } catch {
            // ignore individual failed or aborted fetch
          }
        }),
      );
      if (!cancelled) {
        setUrlMap(nextMap);
      } else {
        for (const u of createdUrls) {
          URL.revokeObjectURL(u);
        }
      }
    };

    void loadAll();

    return () => {
      cancelled = true;
      controller.abort();
      for (const u of createdUrls) {
        URL.revokeObjectURL(u);
      }
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [job?.id, assetKey, imageUrl]);

  return urlMap;
}
