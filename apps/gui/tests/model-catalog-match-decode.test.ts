// The current GUI decoder preserves the additive top-level catalog_match /
// output_defaulted fields on preview and saved-catalog items: exact and
// same_model matches stay usable, null is the "no match" answer, an omitted
// output_defaulted stays absent, and details remain strictly closed.
import {expect,it} from 'vitest';
import {decodeCatalogPage,decodePreviewPage} from '../src/control/model-catalog-client';

const item={upstream_id:'openai/gpt-5',suggested_id:'gpt-5',importable:true,conflict:false,ambiguous:false,name:null,context_limit:128000,output_limit:32000,declared_capabilities:{tools:null,vision:null,reasoning:null},source_metadata:{context_limit:{source:'catalog',status:'fresh',fetched_at:'2026-12-02T00:00:00Z'},output_limit:{source:'catalog',status:'fresh',fetched_at:'2026-12-02T00:00:00Z'}},list_price:null};
const page=(items:unknown[])=>({provider:'p',config_revision:'a'.repeat(64),status:'loaded',updated_at:'2026-12-02T00:00:00Z',list_source:'provider',reference_provider:null,reference_updated_at:null,reference_version:null,reference_providers:[],items,next_cursor:null,total:items.length,truncated:false});

it('Preview decodes exact and same_model catalog matches instead of stripping them',()=>{
 const decoded=decodePreviewPage({status:'loaded',total:3,truncated:false,items:[
  {...item,catalog_match:'same_model',output_defaulted:true},
  {...item,catalog_match:'exact'},
  {...item,upstream_id:'unknown',suggested_id:'unknown',catalog_match:null,context_limit:null,output_limit:null,source_metadata:{}},
 ]});
 expect(decoded.items[0]!.context_limit).toBe(128000);
 expect(decoded.items[0]!.output_limit).toBe(32000);
 expect(decoded.items[0]!.source_metadata.context_limit?.source).toBe('catalog');
 expect(decoded.items[0]!.catalog_match).toBe('same_model');
 expect(decoded.items[0]!.output_defaulted).toBe(true);
 expect(decoded.items[1]!.catalog_match).toBe('exact');
 // An omitted flag stays absent rather than becoming false.
 expect(decoded.items[1]).not.toHaveProperty('output_defaulted');
 // An explicit null is the Core's "no match" answer, distinct from omission.
 expect(decoded.items[2]!.catalog_match).toBeNull();
 expect(decoded.items[2]!.context_limit).toBeNull();
});

it('Saved catalog pages keep catalog_match and let an item output_defaulted override the page flag',()=>{
 const decoded=decodeCatalogPage(page([{...item,catalog_match:'exact'},{...item,upstream_id:'x',suggested_id:'x',catalog_match:null}]));
 expect(decoded.items[0]!.catalog_match).toBe('exact');
 expect(decoded.items[0]).not.toHaveProperty('output_defaulted');
 expect(decoded.items[1]!.catalog_match).toBeNull();
 const pageDefaulted=decodeCatalogPage({...page([{...item,catalog_match:'same_model'}]),output_defaulted:true});
 expect(pageDefaulted.output_defaulted).toBe(true);
 expect(pageDefaulted.items[0]!.output_defaulted).toBe(true);
 const itemFalse=decodeCatalogPage({...page([{...item,catalog_match:'same_model',output_defaulted:false}]),output_defaulted:true});
 expect(itemFalse.items[0]!.output_defaulted).toBe(false);
});

it('A response without the additive fields still decodes with both fields absent',()=>{
 const saved=decodeCatalogPage(page([item]));
 expect(saved.items[0]).not.toHaveProperty('catalog_match');
 expect(saved.items[0]).not.toHaveProperty('output_defaulted');
 const preview=decodePreviewPage({status:'loaded',total:1,truncated:false,items:[item]});
 expect(preview.items[0]).not.toHaveProperty('catalog_match');
 expect(preview.items[0]).not.toHaveProperty('output_defaulted');
});

it('Unknown top-level additions are ignored and never echoed into the decoded shape',()=>{
 const decoded=decodePreviewPage({status:'loaded',total:1,truncated:false,future_flag:true,items:[{...item,catalog_match:'exact',future_item_flag:'x'}]});
 expect(decoded.items[0]!.catalog_match).toBe('exact');
 expect(decoded).not.toHaveProperty('future_flag');
 expect(decoded.items[0]).not.toHaveProperty('future_item_flag');
 expect(()=>decodePreviewPage({status:'loaded',total:1,truncated:false,items:[{...item,catalog_match:'fuzzy'}]})).toThrow();
 expect(()=>decodePreviewPage({status:'loaded',total:1,truncated:false,items:[{...item,output_defaulted:'yes'}]})).toThrow();
});

it('catalog_match and output_defaulted are refused inside the strictly decoded details object',()=>{
 const comparison={status:'same',official_provider:'openai',official_id:'gpt-5',differing_fields:[],reference_source:'models.dev'};
 const details={source:'provider',context_window:128000,max_input_tokens:null,max_output_tokens:32000,input_modalities:null,output_modalities:null,tools:null,vision:null,reasoning:null,comparison};
 expect(()=>decodePreviewPage({status:'loaded',total:1,truncated:false,items:[{...item,details:{...details,catalog_match:'same_model'}}]})).toThrow();
 expect(()=>decodePreviewPage({status:'loaded',total:1,truncated:false,items:[{...item,details:{...details,output_defaulted:true}}]})).toThrow();
 expect(()=>decodePreviewPage({status:'loaded',total:1,truncated:false,items:[{...item,details}]})).not.toThrow();
});
