const integer = new Intl.NumberFormat("en-US", { maximumFractionDigits: 0 });
const decimal = new Intl.NumberFormat("en-US", { maximumFractionDigits: 1 });
const precise = new Intl.NumberFormat("en-US", { maximumFractionDigits: 2 });
const clock = new Intl.DateTimeFormat(undefined, { hour: "numeric", minute: "2-digit", second: "2-digit" });

export const missing = "not available";

export const known = (value) => value !== null && value !== undefined;

export function count(value) {
  return known(value) ? integer.format(value) : missing;
}

export function plural(value, noun, many = noun + "s") {
  return `${integer.format(value)} ${value === 1 ? noun : many}`;
}

export function bytes(value) {
  if (!known(value)) return missing;
  if (value < 1024) return `${integer.format(value)} B`;
  for (const unit of ["KiB", "MiB", "GiB", "TiB"]) {
    value /= 1024;
    if (value < 1024 || unit === "TiB") return `${value < 10 ? decimal.format(value) : integer.format(value)} ${unit}`;
  }
}

export function cores(value) {
  return known(value) ? precise.format(value) : missing;
}

export function rate(value) {
  return known(value) ? decimal.format(value) : missing;
}

export function seconds(millis) {
  if (!known(millis)) return missing;
  if (millis < 60e3) return `${decimal.format(millis / 1000)} s`;
  return duration(millis);
}

export function duration(millis) {
  const total = Math.max(0, Math.round(millis / 1000));
  if (total < 60) return `${total} s`;
  const minutes = Math.floor(total / 60);
  if (minutes < 60) return `${minutes} min`;
  const hours = Math.floor(minutes / 60);
  if (hours < 48) return `${hours} h ${minutes % 60} min`;
  return `${Math.floor(hours / 24)} days`;
}

export function time(value) {
  return clock.format(new Date(value));
}

export function ago(value, now) {
  const age = now - Date.parse(value);
  return age < 1500 ? "just now" : `${duration(age)} ago`;
}

export function share(used, limit) {
  return limit > 0 ? used / limit : 0;
}

export function percent(ratio) {
  if (ratio > 0 && ratio < 0.01) return "under 1%";
  return `${Math.round(ratio * 100)}%`;
}

// range names a histogram bucket exactly as the service fills it: above the
// lower bound, up to and including the upper one.
export function range(bucket) {
  const text = (millis) => (millis >= 1000 ? `${millis / 1000} s` : `${millis} ms`);
  if (!known(bucket.upTo)) return `over ${text(bucket.over)}`;
  if (bucket.over === 0) return `up to ${text(bucket.upTo)}`;
  return `${text(bucket.over)} to ${text(bucket.upTo)}`;
}
