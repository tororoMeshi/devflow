flow: {
	id: "source-edit-lab"
	title: "Single source edit lab"
	purpose: "Verify one bounded source-file edit and its fixed check."
	steps: [{
		id: "edit"
		title: "Edit one existing text file"
		outcome: "fixture/target.txt contains the checked replacement and the fixed check passes."
		inputs: [{path: "fixture/target.txt", required: true}]
		artifacts: [
			{path: "out/proposed-content.txt", required: true},
			{path: "fixture/target.txt", required: true},
		]
		required_checks: ["source_content"]
		approval: {required: true}
	}]
}
