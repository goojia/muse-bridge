// Worker 环境绑定。D1 存队列与记录，R2 存媒体与归档。
export interface Env {
  DB: D1Database;
  MEDIA: R2Bucket;
  BRIDGE_SECRET: string;
  PUBLIC_URL: string;
  CF_ZONE_ID?: string;
  CF_PURGE_TOKEN?: string;
}
