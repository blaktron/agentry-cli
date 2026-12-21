package toolsrv

// The browser tools' descriptions and input schemas, as @playwright/mcp 0.0.83
// (the pinned browser image's server) lists them. They are written here and
// not asked of the browser server at run time: what the model reads of a
// tool must not come from a container a page may have taken over, and AI
// Review reads nothing that is not a result. The real-image test compares
// them with what the pinned image lists.
const browserHubDefinitions = `{
 "browser_click": {
  "description": "Perform click on a web page",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "button": {
     "description": "Button to click, defaults to left",
     "enum": [
      "left",
      "right",
      "middle"
     ],
     "type": "string"
    },
    "doubleClick": {
     "description": "Whether to perform a double click instead of a single click",
     "type": "boolean"
    },
    "element": {
     "description": "Human-readable element description used to obtain permission to interact with the element",
     "type": "string"
    },
    "modifiers": {
     "description": "Modifier keys to press",
     "items": {
      "enum": [
       "Alt",
       "Control",
       "ControlOrMeta",
       "Meta",
       "Shift"
      ],
      "type": "string"
     },
     "type": "array"
    },
    "target": {
     "description": "Exact target element reference from the page snapshot, or a unique element selector",
     "type": "string"
    }
   },
   "required": [
    "target"
   ],
   "type": "object"
  }
 },
 "browser_close": {
  "description": "Close the page",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {},
   "type": "object"
  }
 },
 "browser_console_messages": {
  "description": "Returns all console messages",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "all": {
     "description": "Return all console messages since the beginning of the session, not just since the last navigation. Defaults to false.",
     "type": "boolean"
    },
    "filename": {
     "description": "File name to save the console messages to. Relative file names are resolved against the workspace root. If not provided, messages are returned as text.",
     "type": "string"
    },
    "level": {
     "default": "info",
     "description": "Level of the console messages to return. Each level includes the messages of more severe levels. Defaults to \"info\".",
     "enum": [
      "error",
      "warning",
      "info",
      "debug"
     ],
     "type": "string"
    }
   },
   "required": [
    "level"
   ],
   "type": "object"
  }
 },
 "browser_drag": {
  "description": "Perform drag and drop between two elements",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "endElement": {
     "description": "Human-readable target element description used to obtain the permission to interact with the element",
     "type": "string"
    },
    "endTarget": {
     "description": "Exact target element reference from the page snapshot, or a unique element selector",
     "type": "string"
    },
    "startElement": {
     "description": "Human-readable source element description used to obtain the permission to interact with the element",
     "type": "string"
    },
    "startTarget": {
     "description": "Exact target element reference from the page snapshot, or a unique element selector",
     "type": "string"
    }
   },
   "required": [
    "startTarget",
    "endTarget"
   ],
   "type": "object"
  }
 },
 "browser_drop": {
  "description": "Drop files or MIME-typed data onto an element, as if dragged from outside the page. At least one of \"paths\" or \"data\" must be provided.",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "data": {
     "additionalProperties": {
      "type": "string"
     },
     "description": "Data to drop, as a map of MIME type to string value (e.g. {\"text/plain\": \"hello\", \"text/uri-list\": \"https://example.com\"}).",
     "propertyNames": {
      "type": "string"
     },
     "type": "object"
    },
    "element": {
     "description": "Human-readable element description used to obtain permission to interact with the element",
     "type": "string"
    },
    "paths": {
     "description": "Absolute paths to files to drop onto the element.",
     "items": {
      "type": "string"
     },
     "type": "array"
    },
    "target": {
     "description": "Exact target element reference from the page snapshot, or a unique element selector",
     "type": "string"
    }
   },
   "required": [
    "target"
   ],
   "type": "object"
  }
 },
 "browser_emulate_media": {
  "description": "Emulate CSS media features for the page, for example switch between the light and dark color scheme. Omitted parameters are left unchanged; null clears an override.",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "colorScheme": {
     "anyOf": [
      {
       "enum": [
        "light",
        "dark"
       ],
       "type": "string"
      },
      {
       "type": "null"
      }
     ],
     "description": "Emulates the prefers-color-scheme media feature"
    },
    "contrast": {
     "anyOf": [
      {
       "enum": [
        "more",
        "no-preference"
       ],
       "type": "string"
      },
      {
       "type": "null"
      }
     ],
     "description": "Emulates the prefers-contrast media feature"
    },
    "forcedColors": {
     "anyOf": [
      {
       "enum": [
        "active",
        "none"
       ],
       "type": "string"
      },
      {
       "type": "null"
      }
     ],
     "description": "Emulates the forced-colors media feature"
    },
    "media": {
     "anyOf": [
      {
       "enum": [
        "screen",
        "print"
       ],
       "type": "string"
      },
      {
       "type": "null"
      }
     ],
     "description": "Changes the CSS media type of the page"
    },
    "reducedMotion": {
     "anyOf": [
      {
       "enum": [
        "reduce",
        "no-preference"
       ],
       "type": "string"
      },
      {
       "type": "null"
      }
     ],
     "description": "Emulates the prefers-reduced-motion media feature"
    }
   },
   "type": "object"
  }
 },
 "browser_evaluate": {
  "description": "Evaluate JavaScript expression on page or element",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "element": {
     "description": "Human-readable element description used to obtain permission to interact with the element",
     "type": "string"
    },
    "filename": {
     "description": "File name to save the result to. Relative file names are resolved against the workspace root. If not provided, result is returned as text.",
     "type": "string"
    },
    "function": {
     "description": "() => { /* code */ } or (element) => { /* code */ } when element is provided",
     "type": "string"
    },
    "target": {
     "description": "Exact target element reference from the page snapshot, or a unique element selector",
     "type": "string"
    }
   },
   "required": [
    "function"
   ],
   "type": "object"
  }
 },
 "browser_fill_form": {
  "description": "Fill multiple form fields",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "fields": {
     "description": "Fields to fill in",
     "items": {
      "additionalProperties": false,
      "properties": {
       "element": {
        "description": "Human-readable element description used to obtain permission to interact with the element",
        "type": "string"
       },
       "name": {
        "description": "Human-readable field name",
        "type": "string"
       },
       "target": {
        "description": "Exact target element reference from the page snapshot, or a unique element selector",
        "type": "string"
       },
       "type": {
        "description": "Type of the field",
        "enum": [
         "textbox",
         "checkbox",
         "radio",
         "combobox",
         "slider"
        ],
        "type": "string"
       },
       "value": {
        "description": "Value to fill in the field. If the field is a checkbox, the value should be ` + "`" + `true` + "`" + ` or ` + "`" + `false` + "`" + `. If the field is a combobox, the value should be the text of the option.",
        "type": "string"
       }
      },
      "required": [
       "target",
       "name",
       "type",
       "value"
      ],
      "type": "object"
     },
     "type": "array"
    }
   },
   "required": [
    "fields"
   ],
   "type": "object"
  }
 },
 "browser_find": {
  "description": "Search the accessibility snapshot of the current page for text or a regular expression. Returns matching snapshot nodes with a few lines of surrounding context (like search snippets), each shown under its path from the root of the tree, which is cheaper than capturing the whole snapshot when you only need to locate an element and its ref.",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "filename": {
     "description": "Save results to a file instead of returning them in the response. Relative file names are resolved against the workspace root.",
     "type": "string"
    },
    "maxResults": {
     "description": "Maximum number of matching items to return. Defaults to returning all matches.",
     "type": "number"
    },
    "regex": {
     "description": "Regular expression to search for in the page snapshot. Matching is case-sensitive by default; wrap the pattern in slashes to add flags, e.g. \"/error/i\" for case-insensitive. Provide either text or regex, not both.",
     "type": "string"
    },
    "text": {
     "description": "Plain text to search for in the page snapshot (case-insensitive substring match). Provide either text or regex, not both.",
     "type": "string"
    }
   },
   "type": "object"
  }
 },
 "browser_generate_locator": {
  "description": "Generate locator for the given element to use in tests",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "element": {
     "description": "Human-readable element description used to obtain permission to interact with the element",
     "type": "string"
    },
    "target": {
     "description": "Exact target element reference from the page snapshot, or a unique element selector",
     "type": "string"
    }
   },
   "required": [
    "target"
   ],
   "type": "object"
  }
 },
 "browser_handle_dialog": {
  "description": "Handle a dialog",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "accept": {
     "description": "Whether to accept the dialog.",
     "type": "boolean"
    },
    "promptText": {
     "description": "The text of the prompt in case of a prompt dialog.",
     "type": "string"
    }
   },
   "required": [
    "accept"
   ],
   "type": "object"
  }
 },
 "browser_hover": {
  "description": "Hover over element on page",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "element": {
     "description": "Human-readable element description used to obtain permission to interact with the element",
     "type": "string"
    },
    "target": {
     "description": "Exact target element reference from the page snapshot, or a unique element selector",
     "type": "string"
    }
   },
   "required": [
    "target"
   ],
   "type": "object"
  }
 },
 "browser_navigate": {
  "description": "Navigate to a URL",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "url": {
     "description": "The URL to navigate to",
     "type": "string"
    }
   },
   "required": [
    "url"
   ],
   "type": "object"
  }
 },
 "browser_navigate_back": {
  "description": "Go back to the previous page in the history",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {},
   "type": "object"
  }
 },
 "browser_network_request": {
  "description": "Returns full details (headers and body) of a single network request, or a single part if ` + "`" + `part` + "`" + ` is set. Use the number from browser_network_requests.",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "filename": {
     "description": "File name to save the result to. Relative file names are resolved against the workspace root. If not provided, output is returned as text.",
     "type": "string"
    },
    "index": {
     "description": "1-based index of the request, as printed by browser_network_requests.",
     "maximum": 9007199254740991,
     "minimum": 1,
     "type": "integer"
    },
    "part": {
     "description": "Return only this part of the request. Omit to return full details.",
     "enum": [
      "request-headers",
      "request-body",
      "response-headers",
      "response-body"
     ],
     "type": "string"
    }
   },
   "required": [
    "index"
   ],
   "type": "object"
  }
 },
 "browser_network_requests": {
  "description": "Returns a numbered list of network requests since loading the page. Use browser_network_request with the number to get full details.",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "filename": {
     "description": "File name to save the network requests to. Relative file names are resolved against the workspace root. If not provided, requests are returned as text.",
     "type": "string"
    },
    "filter": {
     "description": "Only return requests whose URL matches this regexp (e.g. \"/api/.*user\").",
     "type": "string"
    },
    "static": {
     "default": false,
     "description": "Whether to include successful static resources like images, fonts, scripts, etc. Defaults to false.",
     "type": "boolean"
    }
   },
   "required": [
    "static"
   ],
   "type": "object"
  }
 },
 "browser_press_key": {
  "description": "Press a key on the keyboard",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "key": {
     "description": "Name of the key to press or a character to generate, such as ` + "`" + `ArrowLeft` + "`" + ` or ` + "`" + `a` + "`" + `",
     "type": "string"
    }
   },
   "required": [
    "key"
   ],
   "type": "object"
  }
 },
 "browser_resize": {
  "description": "Resize the browser window",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "height": {
     "description": "Height of the browser window",
     "type": "number"
    },
    "width": {
     "description": "Width of the browser window",
     "type": "number"
    }
   },
   "required": [
    "width",
    "height"
   ],
   "type": "object"
  }
 },
 "browser_select_option": {
  "description": "Select an option in a dropdown",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "element": {
     "description": "Human-readable element description used to obtain permission to interact with the element",
     "type": "string"
    },
    "target": {
     "description": "Exact target element reference from the page snapshot, or a unique element selector",
     "type": "string"
    },
    "values": {
     "description": "Array of values to select in the dropdown. This can be a single value or multiple values.",
     "items": {
      "type": "string"
     },
     "type": "array"
    }
   },
   "required": [
    "target",
    "values"
   ],
   "type": "object"
  }
 },
 "browser_snapshot": {
  "description": "Capture accessibility snapshot of the current page, this is better than screenshot",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "boxes": {
     "description": "Include each element's bounding box as [box=x,y,width,height] in the snapshot. Coordinates are viewport-relative, in CSS pixels (Element.getBoundingClientRect)",
     "type": "boolean"
    },
    "depth": {
     "description": "Limit the depth of the snapshot tree",
     "type": "number"
    },
    "filename": {
     "description": "Save snapshot to a file instead of returning it in the response. Relative file names are resolved against the workspace root.",
     "type": "string"
    },
    "target": {
     "description": "Exact target element reference from the page snapshot, or a unique element selector",
     "type": "string"
    }
   },
   "type": "object"
  }
 },
 "browser_tabs": {
  "description": "List, create, close, or select a browser tab.",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "action": {
     "description": "Operation to perform",
     "enum": [
      "list",
      "new",
      "close",
      "select"
     ],
     "type": "string"
    },
    "index": {
     "description": "Tab index, used for close/select. If omitted for close, current tab is closed.",
     "type": "number"
    },
    "isolatedContext": {
     "description": "Name of an isolated browser context to create the new tab in, used for new. Tabs in the same isolated context share cookies and storage, tabs in different contexts are fully isolated. If omitted or \"default\", the tab is created in the default context.",
     "type": "string"
    },
    "url": {
     "description": "URL to navigate to in the new tab, used for new.",
     "type": "string"
    }
   },
   "required": [
    "action"
   ],
   "type": "object"
  }
 },
 "browser_type": {
  "description": "Type text into editable element",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "element": {
     "description": "Human-readable element description used to obtain permission to interact with the element",
     "type": "string"
    },
    "slowly": {
     "description": "Whether to type one character at a time. Useful for triggering key handlers in the page. By default entire text is filled in at once.",
     "type": "boolean"
    },
    "submit": {
     "description": "Whether to submit entered text (press Enter after)",
     "type": "boolean"
    },
    "target": {
     "description": "Exact target element reference from the page snapshot, or a unique element selector",
     "type": "string"
    },
    "text": {
     "description": "Text to type into the element",
     "type": "string"
    }
   },
   "required": [
    "target",
    "text"
   ],
   "type": "object"
  }
 },
 "browser_verify_element_visible": {
  "description": "Verify element is visible on the page",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "accessibleName": {
     "description": "ACCESSIBLE_NAME of the element. Can be found in the snapshot like this: ` + "`" + `- role \"{ACCESSIBLE_NAME}\"` + "`" + `",
     "type": "string"
    },
    "role": {
     "description": "ROLE of the element. Can be found in the snapshot like this: ` + "`" + `- {ROLE} \"Accessible Name\":` + "`" + `",
     "type": "string"
    }
   },
   "required": [
    "role",
    "accessibleName"
   ],
   "type": "object"
  }
 },
 "browser_verify_list_visible": {
  "description": "Verify list is visible on the page",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "element": {
     "description": "Human-readable list description",
     "type": "string"
    },
    "items": {
     "description": "Items to verify",
     "items": {
      "type": "string"
     },
     "type": "array"
    },
    "target": {
     "description": "Exact target element reference that points to the list",
     "type": "string"
    }
   },
   "required": [
    "element",
    "target",
    "items"
   ],
   "type": "object"
  }
 },
 "browser_verify_text_visible": {
  "description": "Verify text is visible on the page. Prefer browser_verify_element_visible if possible.",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "text": {
     "description": "TEXT to verify. Can be found in the snapshot like this: ` + "`" + `- role \"Accessible Name\": {TEXT}` + "`" + ` or like this: ` + "`" + `- text: {TEXT}` + "`" + `",
     "type": "string"
    }
   },
   "required": [
    "text"
   ],
   "type": "object"
  }
 },
 "browser_verify_value": {
  "description": "Verify element value",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "element": {
     "description": "Human-readable element description",
     "type": "string"
    },
    "target": {
     "description": "Exact target element reference from the page snapshot",
     "type": "string"
    },
    "type": {
     "description": "Type of the element",
     "enum": [
      "textbox",
      "checkbox",
      "radio",
      "combobox",
      "slider"
     ],
     "type": "string"
    },
    "value": {
     "description": "Value to verify. For checkbox, use \"true\" or \"false\".",
     "type": "string"
    }
   },
   "required": [
    "type",
    "element",
    "target",
    "value"
   ],
   "type": "object"
  }
 },
 "browser_wait_for": {
  "description": "Wait for text to appear or disappear or a specified time to pass. When both text and textGone are provided, waits for the first one to happen",
  "inputSchema": {
   "additionalProperties": false,
   "properties": {
    "text": {
     "description": "The text to wait for",
     "type": "string"
    },
    "textGone": {
     "description": "The text to wait for to disappear",
     "type": "string"
    },
    "time": {
     "description": "The time to wait in seconds, at most 30. When combined with text or textGone, serves as a timeout for them instead of the default action timeout",
     "type": "number"
    }
   },
   "type": "object"
  }
 }
}`
