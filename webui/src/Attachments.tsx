import { useRef, useState } from "react";
import { Icon } from "./Icon";
import { ImageLightbox } from "./ImageLightbox";
import { useT } from "./i18n";
import type { MediaRef } from "./media";

// Attachments shows a message's files under its bubble: images as
// lightbox thumbnails, other files as download chips,
// remote URLs as chips opening in a new tab.
export function Attachments({ media }: { media: MediaRef[] }) {
  const t = useT();
  const [openIndex, setOpenIndex] = useState<number | null>(null);
  const triggerRef = useRef<HTMLButtonElement | null>(null);
  const images = media.filter((m) => m.kind === "image");

  function closeLightbox() {
    setOpenIndex(null);
    requestAnimationFrame(() => triggerRef.current?.focus());
  }

  if (media.length === 0) return null;
  return (
    <>
      <div className="attachments">
        {media.map((m) =>
          m.kind === "link" ? (
            <a key={m.url} className="file-chip link-chip" href={m.url} target="_blank" rel="noopener noreferrer" title={m.url}>
              <Icon name="link" />
              <span className="file-name">{m.name}</span>
            </a>
          ) : m.kind === "image" ? (
            <button key={m.url} type="button" className="media-link" title={m.name} aria-label={t("messages.previewImage", { name: m.name })} onClick={(event) => {
              triggerRef.current = event.currentTarget;
              setOpenIndex(images.indexOf(m));
            }}>
              <img className="media-img" src={m.url} alt={m.name} loading="lazy" />
            </button>
          ) : (
            <a key={m.url} className="file-chip" href={m.url} download={m.name} title={t("messages.download", { name: m.name })}>
              <span className={"file-ico " + fileKindClass(m.name)} aria-hidden="true">{fileExt(m.name)}</span>
              <span className="file-meta">
                <span className="file-name">{m.name}</span>
                <span className="file-sub">{fileKindLabel(m.name)}</span>
              </span>
              <span className="file-dl" aria-hidden="true">
                <Icon name="download" />
              </span>
            </a>
          ),
        )}
      </div>
      {openIndex !== null && <ImageLightbox images={images} index={openIndex} onIndexChange={setOpenIndex} onClose={closeLightbox} />}
    </>
  );
}

// fileExt is a file's extension for its icon, such as "PDF", or "FILE".
export function fileExt(name: string): string {
  const m = /\.([A-Za-z0-9]{1,4})$/.exec(name);
  return m ? m[1].toUpperCase() : "FILE";
}

const FILE_KIND: Record<string, { cls: string; label: string }> = {
  CSV: { cls: "sheet", label: "CSV Spreadsheet" },
  TSV: { cls: "sheet", label: "Spreadsheet" },
  XLS: { cls: "sheet", label: "Excel Spreadsheet" },
  XLSX: { cls: "sheet", label: "Excel Spreadsheet" },
  ODS: { cls: "sheet", label: "Spreadsheet" },
  PDF: { cls: "pdf", label: "PDF Document" },
  DOC: { cls: "doc", label: "Word Document" },
  DOCX: { cls: "doc", label: "Word Document" },
  RTF: { cls: "doc", label: "Document" },
  MD: { cls: "doc", label: "Markdown" },
  TXT: { cls: "doc", label: "Plain Text" },
  JSON: { cls: "code", label: "JSON Data" },
  YAML: { cls: "code", label: "YAML Config" },
  YML: { cls: "code", label: "YAML Config" },
  TOML: { cls: "code", label: "TOML Config" },
  XML: { cls: "code", label: "XML Data" },
  HTML: { cls: "code", label: "HTML" },
  CSS: { cls: "code", label: "Stylesheet" },
  JS: { cls: "code", label: "JavaScript" },
  TS: { cls: "code", label: "TypeScript" },
  TSX: { cls: "code", label: "TypeScript" },
  JSX: { cls: "code", label: "JavaScript" },
  PY: { cls: "code", label: "Python" },
  GO: { cls: "code", label: "Go Source" },
  RS: { cls: "code", label: "Rust Source" },
  SH: { cls: "code", label: "Shell Script" },
  SQL: { cls: "code", label: "SQL" },
  ZIP: { cls: "archive", label: "Archive" },
  TAR: { cls: "archive", label: "Archive" },
  GZ: { cls: "archive", label: "Archive" },
  TGZ: { cls: "archive", label: "Archive" },
  "7Z": { cls: "archive", label: "Archive" },
  RAR: { cls: "archive", label: "Archive" },
  PNG: { cls: "img", label: "Image" },
  JPG: { cls: "img", label: "Image" },
  JPEG: { cls: "img", label: "Image" },
  GIF: { cls: "img", label: "Image" },
  WEBP: { cls: "img", label: "Image" },
  SVG: { cls: "img", label: "Vector Image" },
};

// fileKindClass returns the semantic badge color class for a filename.
export function fileKindClass(name: string, kind?: string): string {
  if (kind === "image") return "img";
  return FILE_KIND[fileExt(name)]?.cls ?? "neutral";
}

// fileKindLabel returns a concise human-readable file type subtitle.
export function fileKindLabel(name: string): string {
  return FILE_KIND[fileExt(name)]?.label ?? "Attachment";
}
