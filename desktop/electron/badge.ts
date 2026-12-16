// Only data URLs are accepted: nativeImage must never interpret input as a path.
export function parseBadgePayload(count: unknown, image: unknown): { count: number; image: Buffer | null } | null {
  if (typeof count !== 'number' || !Number.isSafeInteger(count) || count < 0) return null;
  if (image == null) return { count, image: null };
  if (typeof image !== 'string' || image.length > 16384 || !/^data:image\/png;base64,(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/.test(image)) return null;
  const encoded = image.slice('data:image/png;base64,'.length);
  const bytes = Buffer.from(encoded, 'base64');
  if (bytes.toString('base64') !== encoded || !bytes.subarray(0, 8).equals(Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]))) return null;
  return { count, image: bytes };
}
