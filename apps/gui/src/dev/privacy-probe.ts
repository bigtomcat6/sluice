// Included only in an explicitly compiled debug native trial (or unit dev).
// App supplies its EXISTING mounted controllers, never a second test controller.
import { onMounted,onUnmounted,watch,type ShallowRef } from "vue";
import type { PrivacyController } from "../composables/usePrivacy";
import type { MaskingController } from "../composables/useMasking";
import type { ConnectionState } from "../control/state/store";

type TrialWindow = Window & { __privacyTrial?:{nonce:string;document:number}; __TAURI_INTERNALS__?:{invoke:(command:string,args:unknown)=>Promise<unknown>} };
export function bindPrivacyProbe(privacy:PrivacyController,masking:MaskingController,state:ShallowRef<ConnectionState>,disconnect:()=>void) {
  const trialWindow=window as TrialWindow,trial=trialWindow.__privacyTrial;
  if(!trial || !/^[a-f0-9]{32}$/.test(trial.nonce) || trial.document!==1)return;
  const nonce=trial.nonce,document=trial.document;
  let active=true,started=false,stage="mounted";
  const invoke=(action:unknown)=>trialWindow.__TAURI_INTERNALS__?.invoke("privacy_probe",{action})??Promise.reject(Error("probe_unavailable"));
  const check=(ok:boolean)=>{if(!active || !ok)throw Error("probe_failed");};
  const progress=async(step:string,status:"started"|"completed"|"failed")=>{check(await invoke({kind:"diagnostic",nonce,document,stage:step,status})===true);};
  const begin=async(step:string)=>{stage=step;await progress(step,"started");};
  const report=async(step:string,ok:boolean)=>{stage=step;check(ok);check(await invoke({kind:"observe",observation:{nonce,document,step,ok}})===true);await progress(step,"completed");};
  const request=async(mode:string)=>{check(await invoke({kind:"request",nonce,document,mode})===true);};
  async function run() {
    const generation=state.value.generation,epoch=state.value.snapshot?.server_epoch;
    const current=()=>active && state.value.generation===generation && state.value.snapshot?.server_epoch===epoch;
    try {
      await report("mounted",current());
      await begin("reload");privacy.setVisible(true);const reloaded=await privacy.reload();
      check(await invoke({kind:"reload_state",nonce,document,flags:{reload_returned:reloaded,current_identity:current(),controller_available:privacy.available.value,document_available:privacy.document.value?.available??null,has_draft:!!privacy.draft.value,unsupported:privacy.unsupported.value,model_supported:privacy.document.value?.model.supported??null,model_installed:privacy.document.value?.model.installed??null}})===true);
      check(reloaded);check(current() && privacy.available.value && !!privacy.draft.value && privacy.document.value?.model.supported===true);
      const revision=privacy.baseRevision.value;
      privacy.draft.value!.enabled=true;privacy.draft.value!.personal=true;privacy.draft.value!.model_enabled=true;
      privacy.draft.value!.words=["native@example.invalid"];
      await begin("saved");await privacy.save();
      await report("saved",current() && privacy.baseRevision.value!==revision && privacy.document.value?.settings.enabled===true && privacy.document.value.settings.model_enabled===true && privacy.document.value.model.installed===true);
      await begin("preview");await privacy.preview("native@example.invalid");
      await report("preview",current() && !!privacy.previewResult.value && privacy.previewResult.value.hits.length>0 && !privacy.previewResult.value.text.includes("native@example.invalid"));
      for(const mode of ["ordinary","stream","tools"]){await begin(mode);await request(mode);await report(mode,current());}
      await begin("observed");for(let n=0;n<40;n++){await masking.refresh();if(masking.records.value.length>=3)break;await new Promise(resolve=>setTimeout(resolve,50));}
      await report("observed",current() && masking.records.value.length>=3 && masking.records.value.some(r=>r.counts.masked>0 && r.counts.restored>0));
      await begin("cleared");await masking.clear();await report("cleared",current() && masking.records.value.length===0 && masking.detail.value===null);
      const originalID=privacy.document.value?.settings.model_id ?? privacy.draft.value?.model_id;if(!originalID)throw Error("probe_failed");
      await begin("cancelled");await request("cancel");await privacy.modelOperation("cancel",originalID);
      await report("cancelled",current() && !privacy.busy.value);
      await begin("unloaded");await privacy.modelOperation("remove",originalID);
      // Policy is global, so prove it closed; artifacts stay keyed by the
      // original target even if another editor changed the selection meanwhile.
      const observed=privacy.document.value,removed=observed?.models[originalID];
      await report("unloaded",current() && privacy.removeOutcome.value==="success" && privacy.docSync.value==="synced" && observed?.settings.model_enabled===false && removed?.running===false && removed.installed===false);
      await begin("cleanup");privacy.setVisible(false);masking.close();disconnect();
      await report("cleanup",privacy.draft.value===null && privacy.document.value===null && privacy.previewResult.value===null && masking.detail.value===null);
      await begin("finish");check(await invoke({kind:"finish",nonce,document})===true);
    }catch{await invoke({kind:"diagnostic",nonce,document,stage,status:"failed"}).catch(()=>{}); /* Closed stage only; never forward raw exceptions. */}
  }
  onMounted(()=>{void progress("waiting_connection","started").catch(()=>{});const stop=watch(state,value=>{if(!started && value.phase==="connected" && !value.stale && value.snapshot){started=true;stop();void run();}},{flush:"post"});
    if(state.value.phase==="connected" && state.value.snapshot){started=true;stop();void run();}
  });
  onUnmounted(()=>{active=false;});
}
