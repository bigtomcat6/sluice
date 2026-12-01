// The sidebar's pages and labels. App.vue renders them, appearance settings
// persist which are hidden and which opens first, and Settings lists them.
export const navPages = ["路由", "实时路由", "提供商", "模型", "运行状态", "脱敏", "应用连接", "OpenCode 配置"] as const;
export type NavPage = typeof navPages[number];
export const pages = ["路由", "应用连接", "OpenCode 配置", "实时路由", "运行状态", "脱敏", "提供商", "模型", "设置"] as const;
export type AppPage = typeof pages[number] | "服务";
export const pageLabels: Record<typeof pages[number], string> = {
  路由: "路由流水线", 实时路由: "实时路由", 提供商: "AI 服务", 模型: "模型", 运行状态: "用量", 脱敏: "脱敏", 应用连接: "应用连接", "OpenCode 配置": "OpenCode 配置", 设置: "设置",
};
export const navGroups = [
  { label: "日常", pages: ["路由", "实时路由"] },
  { label: "资源", pages: ["提供商", "模型"] },
  { label: "记录", pages: ["运行状态", "脱敏"] },
  { label: "接入", pages: ["应用连接", "OpenCode 配置"] },
] as const satisfies readonly { label: string; pages: readonly NavPage[] }[];
