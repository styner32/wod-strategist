export const cacheDirectory = "";
export const documentDirectory = "";
export const FileSystemUploadType = {
  BINARY_CONTENT: 0,
  MULTIPART: 1,
};

export type UploadProgressData = {
  totalBytesSent: number;
  totalBytesExpectedToSend: number;
};

export async function getInfoAsync(_uri: string) {
  return { exists: false, isDirectory: false, size: 0 };
}

export async function makeDirectoryAsync() {}
export async function readDirectoryAsync() {
  return [];
}
export async function deleteAsync() {}
export async function copyAsync() {}
export async function writeAsStringAsync() {}
export async function downloadAsync() {
  throw new Error("Downloads are disabled in preview mode");
}
export async function uploadAsync() {
  throw new Error("Uploads are disabled in preview mode");
}
export function createUploadTask() {
  throw new Error("Uploads are disabled in preview mode");
}

export class Directory {
  exists = false;
  constructor(..._args: any[]) {}
  list() {
    return [];
  }
}

export class File {
  exists = false;
  size = 0;
  constructor(..._args: any[]) {}
  delete() {}
}

export const Paths = {
  document: "",
  cache: "",
};
