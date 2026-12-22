jest.mock("react", () => jest.requireActual("../../node_modules/react"));
jest.mock("react-router-dom", () => {
  const React = require("react");
  return {
    Link: ({ to, children }: any) => React.createElement("a", { href: to }, children),
  };
});

import { createElement } from "react";
import { UploadPage } from "../src/upload/UploadPage";

const { act, create } = require("react-test-renderer");

it("directs old upload links to mobile recording without an upload form or API calls", async () => {
  const fetch = jest.spyOn(global, "fetch").mockRejectedValue(new Error("Unexpected request"));
  let tree: ReturnType<typeof create>;
  try {
    await act(async () => { tree = create(createElement(UploadPage)); });
    expect(JSON.stringify(tree!.toJSON())).toContain("모바일 앱에서 운동을 촬영");
    expect(tree!.root.findByType("a").props.href).toBe("/");
    expect(tree!.root.findAllByType("form")).toHaveLength(0);
    expect(tree!.root.findAllByProps({ type: "file" })).toHaveLength(0);
    expect(fetch).not.toHaveBeenCalled();
  } finally {
    await act(async () => tree?.unmount());
    fetch.mockRestore();
  }
});
