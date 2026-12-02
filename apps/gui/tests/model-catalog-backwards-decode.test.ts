// Backwards decoder proof: an older GUI decoder must accept the additive
// top-level catalog_match / output_defaulted fields on preview and saved-catalog
// items (unknown top-level fields are ignored), while details stay strictly
// closed and never carry catalog_match.
import {expect,it} from 'vitest';
import {decodeCatalogPage,decodePreviewPage} from '../src/control/model-catalog-client';

const item={upstream_id:'openai/gpt-5',suggested_id:'gpt-5',importable:true,conflict:false,ambiguous:false,name:null,context_limit:128000,output_limit:32000,declared_capabilities:{tools:null,vision:null,reasoning:null},source_metadata:{context_limit:{source:'catalog',status:'fresh',fetched_at:'2026-12-02T00:00:00Z'},output_limit:{source:'catalog',status:'fresh',fetched_at:'2026-12-02T00:00:00Z'}},list_price:null};

it('An older GUI decoder accepts catalog_match and output_defaulted on preview items',()=>{
 const page=decodePreviewPage({status:'loaded',total:1,truncated:false,items:[{...item,catalog_match:'same_model',output_defaulted:true},{...item,upstream_id:'unknown',suggested_id:'unknown',catalog_match:null,context_limit:null,output_limit:null,source_metadata:{}}]});
 expect(page.items[0]!.context_limit).toBe(128000);
 expect(page.items[0]!.output_limit).toBe(32000);
 expect(page.items[0]!.source_metadata.context_limit?.source).toBe('catalog');
 // The additive fields are ignored, not echoed into the decoded shape.
 expect(page.items[0]).not.toHaveProperty('catalog_match');
 expect(page.items[0]).not.toHaveProperty('output_defaulted');
 expect(page.items[1]!.context_limit).toBeNull();
});

it('An older GUI decoder accepts catalog_match on saved-catalog items and omitted output_defaulted',()=>{
 const page=decodeCatalogPage({provider:'p',config_revision:'a'.repeat(64),status:'loaded',updated_at:'2026-12-02T00:00:00Z',list_source:'provider',reference_provider:null,reference_updated_at:null,reference_version:null,reference_providers:[],items:[{...item,catalog_match:'exact'}],next_cursor:null,total:1,truncated:false});
 expect(page.items[0]!.context_limit).toBe(128000);
 expect(page.items[0]).not.toHaveProperty('catalog_match');
});

it('catalog_match is refused inside the strictly decoded details object',()=>{
 const comparison={status:'same',official_provider:'openai',official_id:'gpt-5',differing_fields:[],reference_source:'models.dev'};
 const details={source:'provider',context_window:128000,max_input_tokens:null,max_output_tokens:32000,input_modalities:null,output_modalities:null,tools:null,vision:null,reasoning:null,comparison};
 expect(()=>decodePreviewPage({status:'loaded',total:1,truncated:false,items:[{...item,details:{...details,catalog_match:'same_model'}}]})).toThrow();
 expect(()=>decodePreviewPage({status:'loaded',total:1,truncated:false,items:[{...item,details}]})).not.toThrow();
});
