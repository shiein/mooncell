const encoder = new TextEncoder();
const decoder = new TextDecoder();
const iterations = 600_000;

const keyFor = (user, resource) => 'mc:ssh-credential:' + JSON.stringify([user, resource.id]);
const scopeFor = (user, resource) => JSON.stringify([
  user, resource.id, resource.host, resource.port, resource.username, resource.hostKeySha256,
]);
const encode = (data) => btoa(String.fromCharCode(...new Uint8Array(data)));
const decode = (data) => Uint8Array.from(atob(data), (c) => c.charCodeAt(0));

export function canEncryptServerPassword() {
  return Boolean(globalThis.crypto?.subtle);
}

export function hasServerPassword(user, resource) {
  try {
    return localStorage.getItem(keyFor(user, resource)) !== null;
  } catch (_) {
    return false;
  }
}

export function forgetServerPassword(user, resource) {
  localStorage.removeItem(keyFor(user, resource));
}

async function deriveKey(passphrase, salt) {
  const source = await crypto.subtle.importKey('raw', encoder.encode(passphrase), 'PBKDF2', false, ['deriveKey']);
  return crypto.subtle.deriveKey(
    { name: 'PBKDF2', hash: 'SHA-256', salt, iterations },
    source, { name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt'],
  );
}

export async function saveServerPassword(user, resource, password, passphrase) {
  if (!canEncryptServerPassword()) throw new Error('请通过 HTTPS 使用本地密码保存');
  if (passphrase.length < 12) throw new Error('本地加密口令至少需要 12 个字符');
  const salt = crypto.getRandomValues(new Uint8Array(16));
  const iv = crypto.getRandomValues(new Uint8Array(12));
  const key = await deriveKey(passphrase, salt);
  const aad = encoder.encode(scopeFor(user, resource));
  const ciphertext = await crypto.subtle.encrypt({ name: 'AES-GCM', iv, additionalData: aad }, key, encoder.encode(password));
  localStorage.setItem(keyFor(user, resource), JSON.stringify({
    v: 1, salt: encode(salt), iv: encode(iv), data: encode(ciphertext),
  }));
}

export async function readServerPassword(user, resource, passphrase) {
  if (!canEncryptServerPassword()) throw new Error('请通过 HTTPS 解密已保存的密码');
  try {
    const entry = JSON.parse(localStorage.getItem(keyFor(user, resource)));
    if (entry?.v !== 1 || typeof entry.data !== 'string' || entry.data.length > 12_000) throw new Error();
    const salt = decode(entry.salt);
    const iv = decode(entry.iv);
    if (salt.length !== 16 || iv.length !== 12) throw new Error();
    const key = await deriveKey(passphrase, salt);
    const aad = encoder.encode(scopeFor(user, resource));
    const plaintext = await crypto.subtle.decrypt({ name: 'AES-GCM', iv, additionalData: aad }, key, decode(entry.data));
    return decoder.decode(plaintext);
  } catch (_) {
    throw new Error('无法解密已保存的密码，请检查本地口令或重新输入 SSH 密码');
  }
}
