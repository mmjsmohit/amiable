const rawUrl = process.env.NEXT_PUBLIC_API_URL;
const apiUrl: string = rawUrl
  ? rawUrl.startsWith("http://") || rawUrl.startsWith("https://")
    ? rawUrl
    : `https://${rawUrl}`
  : "http://localhost:8000";

export { apiUrl };
