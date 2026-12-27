package graphql

const maxSelectionComplexity = 1000

func selectionComplexity(query string) int {
	selectionDepth := 0
	argumentDepth := 0
	complexity := 0
	for index := 0; index < len(query); {
		current := query[index]
		if current == '#' {
			for index < len(query) && query[index] != '\n' {
				index++
			}
			continue
		}
		if current == '"' {
			if index+2 < len(query) && query[index:index+3] == `"""` {
				index += 3
				for index+2 < len(query) && query[index:index+3] != `"""` {
					index++
				}
				if index+2 < len(query) {
					index += 3
				}
				continue
			}
			index++
			for index < len(query) {
				if query[index] == '\\' {
					index += 2
					continue
				}
				if query[index] == '"' {
					index++
					break
				}
				index++
			}
			continue
		}
		if isGraphQLNameStart(current) {
			start := index
			index++
			for index < len(query) && isGraphQLNameContinue(query[index]) {
				index++
			}
			if selectionDepth > 0 && argumentDepth == 0 && index > start {
				complexity++
			}
			continue
		}
		switch current {
		case '(':
			argumentDepth++
		case ')':
			if argumentDepth > 0 {
				argumentDepth--
			}
		case '{':
			if argumentDepth == 0 {
				selectionDepth++
			}
		case '}':
			if argumentDepth == 0 && selectionDepth > 0 {
				selectionDepth--
			}
		}
		index++
	}
	return complexity
}

func isGraphQLNameStart(value byte) bool {
	return value == '_' || value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z'
}

func isGraphQLNameContinue(value byte) bool {
	return isGraphQLNameStart(value) || value >= '0' && value <= '9'
}
