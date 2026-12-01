import { createApp } from "vue";
import App from "./App.vue";

createApp(App).mount("#app");

if (import.meta.env.DEV && import.meta.env.VITE_GUI_G0_PROBE === "1") {
  void import("./dev/runtime-probe").then(({ runRuntimeProbe }) => runRuntimeProbe());
}
