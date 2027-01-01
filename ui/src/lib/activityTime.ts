const dateTime = new Intl.DateTimeFormat(undefined, {
  month: "short", day: "numeric", hour: "numeric", minute: "2-digit",
});
const zonedDateTime = new Intl.DateTimeFormat(undefined, {
  month: "short", day: "numeric", hour: "numeric", minute: "2-digit", timeZoneName: "short",
});

export function formatActivityRange(from: number, to: number, showZone = false): string {
  const start = new Date(from * 1000);
  const end = new Date(to * 1000);
  if (start.getTimezoneOffset() !== end.getTimezoneOffset()) {
    return `${zonedDateTime.format(start)} – ${zonedDateTime.format(end)}`;
  }
  if (showZone) {
    const zone = zonedDateTime.formatToParts(start).find((part) => part.type === "timeZoneName")?.value;
    return `${dateTime.formatRange(start, end)} ${zone ?? ""}`.trimEnd();
  }
  return dateTime.formatRange(start, end);
}

const bucketLabels: Record<number, string> = {
  300: "5 minutes",
  1800: "30 minutes",
  3600: "hour",
  10800: "3 hours",
  86400: "day",
};

/** A graph bucket's length, to follow "per". */
export function bucketLabel(seconds: number): string {
  return bucketLabels[seconds] ?? `${seconds / 60} minutes`;
}
