import React from 'react';
import { Loader2 } from 'lucide-react';
import { useAuthBlobUrl } from '../hooks/useAuthBlobUrl';

export interface AuthImageProps {
  src: string;
  alt: string;
  className?: string;
  onClick?: () => void;
}

export const AuthImage: React.FC<AuthImageProps> = ({ src, alt, className, onClick }) => {
  const { blobUrl, loading, error } = useAuthBlobUrl(src);

  if (loading) {
    return (
      <div className="code-markdocx-img-placeholder">
        <Loader2 size={18} className="code-markdocx-spin" />
        <span>加载原图中...</span>
      </div>
    );
  }

  if (error || !blobUrl) {
    return (
      <div className="code-markdocx-img-placeholder is-error">
        <span>{error || '原图不可用'}</span>
      </div>
    );
  }

  return <img src={blobUrl} alt={alt} className={className} onClick={onClick} />;
};
