flow: {
 id: "contract-inputs"
 title: "Two Step Input Artifact validation"
 purpose: "Generate requirements and consume verified evidence in an isolated Codex design step."
 steps: [{
  id: "requirements"
  title: "Requirements"
  outcome: "out/requirements.md contains a Requirements heading and REQ-ALPHA-731 with its acceptance criterion."
  artifacts: [{path: "out/requirements.md", required: true}]
  required_checks: ["requirements_structure"]
 }, {
  id: "design"
  title: "Design"
  outcome: "out/design.md contains a Design heading, traces REQ-ALPHA-731, and reproduces the exact acceptance criterion from the input artifact."
  inputs: [{path: "out/requirements.md", required: true}]
  artifacts: [{path: "out/design.md", required: true}]
  required_checks: ["design_traceability"]
  approval: {required: true}
 }]
}
